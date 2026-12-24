//! Only local process counters are returned over the private health socket.
use std::{
    fs,
    sync::atomic::{AtomicUsize, Ordering},
};

use serde::Serialize;

pub static QUEUED: AtomicUsize = AtomicUsize::new(0);
pub static ACTIVE_HTTP: AtomicUsize = AtomicUsize::new(0);
pub static ACTIVE_WS: AtomicUsize = AtomicUsize::new(0);

// Count only accepted connections. The queue ends at request validation,
// before body reads and dialing. An overloaded worker rejects new arrivals.
pub struct Ticket(&'static AtomicUsize);

impl Ticket {
    pub fn new(value: &'static AtomicUsize) -> Self {
        value.fetch_add(1, Ordering::Relaxed);
        Self(value)
    }
}

impl Drop for Ticket {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

#[derive(Serialize)]
pub struct Health {
    #[serde(skip_serializing_if = "Option::is_none")]
    resident_bytes: Option<usize>,
    #[serde(skip_serializing_if = "Option::is_none")]
    fd_count: Option<usize>,
    active_http: usize,
    active_ws: usize,
    queued: usize,
}

impl Health {
    pub fn snapshot() -> Self {
        Self {
            resident_bytes: rss(),
            fd_count: descriptors(),
            active_http: ACTIVE_HTTP.load(Ordering::Relaxed),
            active_ws: ACTIVE_WS.load(Ordering::Relaxed),
            queued: QUEUED.load(Ordering::Relaxed),
        }
    }
}

fn rss() -> Option<usize> {
    let status = fs::read_to_string("/proc/self/status").ok()?;
    let line = status.lines().find_map(|s| s.strip_prefix("VmRSS:"))?;
    let kib = line.strip_suffix(" kB")?.trim().parse::<usize>().ok()?;
    kib.checked_mul(1024)
}

fn descriptors() -> Option<usize> {
    // Linux counts the descriptor held by read_dir itself.
    let mut n = 0usize;
    for entry in fs::read_dir("/proc/self/fd").ok()? {
        entry.ok()?;
        n += 1;
    }
    n.checked_sub(1)
}
