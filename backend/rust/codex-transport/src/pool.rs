//! Reuse is opt-in. Go assigns a private scope only to eligible auxiliary
//! requests. Every business request and every WebSocket has its own socket.
use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
    time::Duration,
};

use aws_lc_rs::digest::{Context, SHA256};
use bytes::Bytes;
use http_body_util::Full;
use hyper::client::conn::{http1, http2};
use hyper_util::rt::{TokioExecutor, TokioIo};
use tokio::{sync::Mutex as SlotLock, task::JoinHandle, time::Instant};

use crate::{
    ipc::{Failure, Query, Result},
    network::{Network, Request},
};

const MAX_ENTRIES: usize = 128;
const IDLE: Duration = Duration::from_secs(90);
type Key = [u8; 32];
type Slot = Arc<SlotLock<Option<Session>>>;
type Sender = http2::SendRequest<Full<Bytes>>;

// Never keep the plaintext proxy URL or credentials in a cache key. The
// authority includes the destination port. Trust configuration is immutable
// for the lifetime of a Network and its pool.
fn key(req: &Request, q: &Query) -> Option<Key> {
    if q.scope.is_empty() {
        return None;
    }
    let mut hash = Context::new(&SHA256);
    let mut field = |data: &[u8]| {
        hash.update(&(data.len() as u64).to_be_bytes());
        hash.update(data);
    };
    field(q.scope.as_bytes());
    field(req.uri.authority()?.as_str().as_bytes());
    field(q.proxy.as_bytes());
    for (name, value) in &req.headers {
        if value.is_sensitive() {
            field(name.as_str().as_bytes());
            field(value.as_bytes());
        }
    }
    let mut key = [0u8; 32];
    key.copy_from_slice(hash.finish().as_ref());
    Some(key)
}

// A sole cache reference is idle. Each active stream holds its own reference
// until the entire response has been forwarded or Go disconnects.
pub struct Driver {
    task: JoinHandle<()>,
    last_used: Mutex<Instant>,
}

impl Drop for Driver {
    fn drop(&mut self) {
        self.task.abort();
    }
}

#[derive(Clone)]
pub struct Session {
    sender: Sender,
    driver: Arc<Driver>,
}

impl Drop for Session {
    fn drop(&mut self) {
        *self.driver.last_used.lock().unwrap() = Instant::now();
    }
}

impl Session {
    fn live(&self, now: Instant) -> bool {
        !self.sender.is_closed()
            && !self.driver.task.is_finished()
            && (Arc::strong_count(&self.driver) > 1
                || now.duration_since(*self.driver.last_used.lock().unwrap()) < IDLE)
    }
}

pub enum Connection {
    H1 {
        sender: http1::SendRequest<Full<Bytes>>,
        _driver: Driver,
    },
    H2(Session),
}

impl Connection {
    pub fn is_h2(&self) -> bool {
        matches!(self, Self::H2(_))
    }

    pub async fn send(
        &mut self,
        req: http::Request<Full<Bytes>>,
    ) -> hyper::Result<http::Response<hyper::body::Incoming>> {
        match self {
            Self::H1 { sender, .. } => sender.send_request(req).await,
            Self::H2(session) => session.sender.send_request(req).await,
        }
    }
}

#[derive(Default)]
pub struct Pool(Mutex<HashMap<Key, Slot>>);

impl Pool {
    fn retain(map: &mut HashMap<Key, Slot>, now: Instant) {
        map.retain(|_, slot| {
            // Never retire a dial or a request waiting on one. At most one
            // connection setup per key. No lock during send or streaming.
            Arc::strong_count(slot) > 1
                || slot
                    .try_lock()
                    .map_or(true, |guard| guard.as_ref().is_some_and(|s| s.live(now)))
        });
    }

    pub fn sweep(&self) {
        Self::retain(&mut self.0.lock().unwrap(), Instant::now());
    }

    fn slot(&self, k: Key) -> Option<Slot> {
        let mut map = self.0.lock().unwrap();
        if let Some(s) = map.get(&k) {
            return Some(s.clone());
        }
        if map.len() == MAX_ENTRIES {
            Self::retain(&mut map, Instant::now());
            if map.len() == MAX_ENTRIES {
                // Prefer a dedicated connection to waiting for an idle slot.
                return None;
            }
        }
        Some(map.entry(k).or_default().clone())
    }

    pub async fn connection(&self, net: &Network, req: &Request, q: &Query) -> Result<Connection> {
        let slot = if net.offers_h2() {
            key(req, q).and_then(|k| self.slot(k))
        } else {
            None
        };
        let mut guard = match &slot {
            Some(slot) => {
                let mut cached = slot.lock().await;
                if let Some(session) = cached.as_ref()
                    && session.live(Instant::now())
                {
                    return Ok(Connection::H2(session.clone()));
                }
                *cached = None;
                Some(cached)
            }
            None => None,
        };
        let stream = net.connect(req, q).await?;
        if stream.get_ref().1.alpn_protocol() != Some(b"h2") {
            let (sender, conn) = http1::handshake(TokioIo::new(stream))
                .await
                .map_err(|_| Failure::new("http"))?;
            return Ok(Connection::H1 {
                sender,
                _driver: Driver {
                    task: tokio::spawn(async move {
                        let _ = conn.await;
                    }),
                    last_used: Mutex::new(Instant::now()),
                },
            });
        }
        let (sender, conn) = http2::handshake(TokioExecutor::new(), TokioIo::new(stream))
            .await
            .map_err(|_| Failure::new("http"))?;
        let session = Session {
            sender,
            driver: Arc::new(Driver {
                task: tokio::spawn(async move {
                    let _ = conn.await;
                }),
                last_used: Mutex::new(Instant::now()),
            }),
        };
        if let Some(cached) = guard.as_mut() {
            **cached = Some(session.clone());
        }
        Ok(Connection::H2(session))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn sweep_preserves_dials_and_active_responses_then_expires_idle_sockets() {
        let pool = Pool::default();
        let slot = pool.slot([7; 32]).unwrap();
        pool.sweep();
        assert_eq!(pool.0.lock().unwrap().len(), 1);
        let (io, _peer) = tokio::io::duplex(16 << 10);
        let (sender, conn) = http2::handshake(TokioExecutor::new(), TokioIo::new(io))
            .await
            .unwrap();
        let now = Instant::now();
        let active = Session {
            sender,
            driver: Arc::new(Driver {
                task: tokio::spawn(async move {
                    let _ = conn.await;
                }),
                last_used: Mutex::new(now),
            }),
        };
        *slot.lock().await = Some(active.clone());
        let weak = Arc::downgrade(&active.driver);
        drop(slot);
        let mut entries = pool.0.lock().unwrap();
        Pool::retain(&mut entries, now + IDLE + IDLE);
        assert!(weak.upgrade().is_some());
        drop(active);
        Pool::retain(&mut entries, Instant::now());
        assert_eq!(entries.len(), 1);
        Pool::retain(&mut entries, Instant::now() + IDLE);
        assert!(entries.is_empty());
        assert!(weak.upgrade().is_none());
    }

    #[test]
    fn saturated_pool_bypasses_cache_without_stealing_other_dials() {
        let pool = Pool::default();
        let dials: Vec<_> = (0..MAX_ENTRIES)
            .map(|i| pool.slot([i as u8; 32]).unwrap())
            .collect();
        assert!(pool.slot([255; 32]).is_none());
        assert!(Arc::ptr_eq(&pool.slot([0; 32]).unwrap(), &dials[0]));
        drop(dials);
        pool.sweep();
        assert!(pool.0.lock().unwrap().is_empty());
    }
}
