//! Auxiliary HTTP/2 scopes share sessions. An approved HTTP/1.1 turn
//! exclusively owns its socket until Go confirms successful completion.
//! Unscoped requests and WebSockets always have dedicated connections.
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
    ipc::{Failure, Op, Query, Result},
    network::{Network, Request},
};

const MAX_ENTRIES: usize = 128;
const IDLE: Duration = Duration::from_secs(90);
const TURN_IDLE: Duration = Duration::from_secs(30);
const MAX_TURNS: usize = 128;
const RESPONSES: &str = "/backend-api/codex/responses";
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

// A turn scope can only opt into H1. Never pass a malformed business
// scope or a Responses request through the auxiliary multiplexing path.
#[derive(PartialEq, Eq)]
enum Route {
    Dedicated,
    Auxiliary(Key),
    Turn(Key),
}

fn route(req: &Request, q: &Query, offers_h2: bool, system_h1: bool) -> Route {
    if q.scope.is_empty() || q.op != Op::Http {
        return Route::Dedicated;
    }
    if req.uri.path() == RESPONSES {
        if !offers_h2
            && system_h1
            && req.method == http::Method::POST
            && req.uri.scheme_str() == Some("https")
            && req.uri.query().is_none()
            && q.scope.strip_prefix("turn-h1-v1:").is_some_and(|suffix| {
                suffix.len() == 64
                    && suffix
                        .bytes()
                        .all(|c| matches!(c, b'0'..=b'9' | b'a'..=b'f'))
            })
            && let Some(key) = key(req, q)
        {
            return Route::Turn(key);
        }
        return Route::Dedicated;
    }
    if offers_h2
        && !q
            .scope
            .trim_start()
            .get(..4)
            .is_some_and(|s| s.eq_ignore_ascii_case("turn"))
        && let Some(key) = key(req, q)
    {
        return Route::Auxiliary(key);
    }
    Route::Dedicated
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
        driver: Driver,
        turn: Option<Key>,
    },
    H2(Session),
}

impl Connection {
    pub fn is_h2(&self) -> bool {
        matches!(self, Self::H2(_))
    }

    pub fn is_turn(&self) -> bool {
        matches!(self, Self::H1 { turn: Some(_), .. })
    }

    fn live_turn(&self) -> bool {
        matches!(self, Self::H1 { sender, driver, turn: Some(_) }
            if sender.is_ready() && !sender.is_closed() && !driver.task.is_finished())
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

struct IdleTurn {
    since: Instant,
    conn: Connection,
}

impl IdleTurn {
    fn live(&self, now: Instant) -> bool {
        now.duration_since(self.since) < TURN_IDLE && self.conn.live_turn()
    }
}

#[derive(Default)]
pub struct Pool {
    auxiliary: Mutex<HashMap<Key, Slot>>,
    turns: Mutex<HashMap<Key, IdleTurn>>,
}

impl Pool {
    // Only idle H1 sockets are in the map. Take ownership before any
    // await. Contention, capacity and simultaneous requests all bypass
    // reuse without waiting for another request or dial.
    fn take_turn(&self, key: &Key, now: Instant) -> Option<Connection> {
        let idle = self.turns.try_lock().ok()?.remove(key)?;
        idle.live(now).then_some(idle.conn)
    }

    pub fn confirmed_turn(&self, conn: Connection) {
        let Connection::H1 {
            turn: Some(key), ..
        } = &conn
        else {
            return;
        };
        if !conn.live_turn() {
            return;
        }
        let Ok(mut turns) = self.turns.try_lock() else {
            return;
        };
        let now = Instant::now();
        if turns.len() >= MAX_TURNS {
            turns.retain(|_, idle| idle.live(now));
            if turns.len() >= MAX_TURNS && !turns.contains_key(key) {
                return;
            }
        }
        turns.insert(*key, IdleTurn { since: now, conn });
    }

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
        let now = Instant::now();
        Self::retain(&mut self.auxiliary.lock().unwrap(), now);
        self.turns.lock().unwrap().retain(|_, idle| idle.live(now));
    }

    fn slot(&self, k: Key) -> Option<Slot> {
        let mut map = self.auxiliary.lock().unwrap();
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
        let route = route(req, q, net.offers_h2(), net.allows_turn_h1());
        let (slot, turn) = match route {
            Route::Turn(key) => {
                if let Some(conn) = self.take_turn(&key, Instant::now()) {
                    return Ok(conn);
                }
                (None, Some(key))
            }
            Route::Auxiliary(key) => (self.slot(key), None),
            Route::Dedicated => (None, None),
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
                turn,
                driver: Driver {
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
        assert_eq!(pool.auxiliary.lock().unwrap().len(), 1);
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
        let mut entries = pool.auxiliary.lock().unwrap();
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
        assert!(pool.auxiliary.lock().unwrap().is_empty());
    }

    fn turn() -> Query {
        serde_json::from_value(serde_json::json!({
            "v": 1, "op":"http", "method":"POST",
            "url":"https://chatgpt.com/backend-api/codex/responses",
            "scope":format!("turn-h1-v1:{}", "ab".repeat(32)),
            "headers":[["authorization","Bearer synthetic"],["session-id","session-a"]]
        }))
        .unwrap()
    }

    #[test]
    fn turn_h1_scopes_never_enter_the_auxiliary_pool() {
        let mut q = turn();
        let req = Request::validate(&q, false).unwrap();
        assert!(matches!(route(&req, &q, false, true), Route::Turn(_)));
        for (offers_h2, system) in [(true, true), (true, false), (false, false)] {
            assert!(matches!(
                route(&req, &q, offers_h2, system),
                Route::Dedicated
            ));
        }
        let valid = q.scope.clone();
        for scope in [
            String::new(),
            valid[..valid.len() - 1].to_string(),
            format!("{valid}f"),
            valid.to_ascii_uppercase(),
            valid.replace("ab", "ag"),
            format!(" {valid}"),
            valid.replace("v1:", "v2:"),
            "ab".repeat(32),
        ] {
            q.scope = scope;
            assert!(matches!(route(&req, &q, false, true), Route::Dedicated));
            assert!(matches!(route(&req, &q, true, false), Route::Dedicated));
        }
        for (method, suffix) in [("GET", ""), ("POST", "?query=1"), ("POST", "/compact")] {
            let mut invalid = turn();
            invalid.method = method.into();
            invalid.url.push_str(suffix);
            let req = Request::validate(&invalid, false).unwrap();
            assert!(matches!(
                route(&req, &invalid, false, true),
                Route::Dedicated
            ));
            assert!(matches!(
                route(&req, &invalid, true, false),
                Route::Dedicated
            ));
        }
        let mut aux = turn();
        aux.url = "https://chatgpt.com/backend-api/wham/usage".into();
        aux.method = "GET".into();
        let req = Request::validate(&aux, false).unwrap();
        for scope in [valid, " Turn-h1-v1:short".into(), "turn-h1".into()] {
            aux.scope = scope;
            assert!(matches!(route(&req, &aux, true, false), Route::Dedicated));
        }
        aux.scope = "cd".repeat(32);
        assert!(matches!(
            route(&req, &aux, true, false),
            Route::Auxiliary(_)
        ));
    }

    #[test]
    fn turn_h1_keys_bind_scope_authority_proxy_credentials_and_session() {
        let fingerprint = |q: Query| {
            let req = Request::validate(&q, false).unwrap();
            let Route::Turn(key) = route(&req, &q, false, true) else {
                panic!("missing test turn");
            };
            key
        };
        let baseline = fingerprint(turn());
        let mut changed = turn();
        changed.scope = format!("turn-h1-v1:{}", "cd".repeat(32));
        assert_ne!(baseline, fingerprint(changed));
        let mut changed = turn();
        changed.url = changed.url.replace(".com/", ".com:443/");
        assert_ne!(baseline, fingerprint(changed));
        let mut changed = turn();
        changed.proxy = "http://user:test@localhost:3128".into();
        assert_ne!(baseline, fingerprint(changed));
        for index in [0, 1] {
            let mut changed = turn();
            changed.headers.as_mut().unwrap()[index].1.push('x');
            assert_ne!(baseline, fingerprint(changed));
        }
    }

    #[tokio::test]
    async fn turn_h1_bound_idle_expiry_and_nonblocking_checkout() {
        let pool = Pool::default();
        let mut peers = Vec::new();
        for index in 0..=MAX_TURNS {
            let (io, peer) = tokio::io::duplex(1024);
            peers.push(peer);
            let (mut sender, conn) = http1::handshake(TokioIo::new(io)).await.unwrap();
            let task = tokio::spawn(async move {
                let _ = conn.await;
            });
            tokio::time::timeout(Duration::from_secs(2), sender.ready())
                .await
                .unwrap()
                .unwrap();
            pool.confirmed_turn(Connection::H1 {
                sender,
                turn: Some([index as u8; 32]),
                driver: Driver {
                    task,
                    last_used: Mutex::new(Instant::now()),
                },
            });
        }
        {
            let guard = pool.turns.lock().unwrap();
            assert_eq!(guard.len(), MAX_TURNS);
            assert!(!guard.contains_key(&[MAX_TURNS as u8; 32]));
            assert!(pool.take_turn(&[0; 32], Instant::now()).is_none());
        }
        let lease = pool.take_turn(&[0; 32], Instant::now()).unwrap();
        assert!(pool.take_turn(&[0; 32], Instant::now()).is_none());
        pool.confirmed_turn(lease);
        assert!(
            pool.take_turn(&[0; 32], Instant::now() + TURN_IDLE)
                .is_none()
        );
        for idle in pool.turns.lock().unwrap().values_mut() {
            idle.since -= TURN_IDLE;
        }
        pool.sweep();
        assert!(pool.turns.lock().unwrap().is_empty());
    }
}
