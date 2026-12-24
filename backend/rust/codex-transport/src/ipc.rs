// One HTTP request or one WebSocket per Unix connection. No multiplexing and no
// retransmission. A protocol error or disconnect discards the entire connection.
use std::{sync::Arc, time::Duration};

use http::{HeaderMap, StatusCode, Version};
use serde::{Deserialize, Serialize};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::unix::{ReadHalf, WriteHalf},
    sync::{OwnedSemaphorePermit, Semaphore},
    time::timeout,
};

pub const BUILD: &str = match option_env!("SUB2API_CODEX_RUST_BUILD") {
    Some(value) => value,
    None => concat!(env!("CARGO_PKG_NAME"), "/", env!("CARGO_PKG_VERSION")),
};
pub const VERSION: &str = "0.180.0";
const IPC_VERSION: u8 = 1;
pub const MAX_REQUEST: usize = 128 << 20;
pub const MAX_RESPONSE_WS: usize = 16 << 20;
const MAX_META: usize = 128 << 10;
const IO_LIMIT: Duration = Duration::from_secs(30);

pub type Result<T> = std::result::Result<T, Failure>;

// Messages never contain upstream errors, URLs, headers, or application data.
// An unsent=true response is a proof confined to the pre-write phase.
#[derive(Debug, Clone, Copy, Serialize)]
pub struct Failure {
    pub code: &'static str,
    pub unsent: bool,
}

impl Failure {
    pub const fn new(code: &'static str) -> Self {
        Self {
            code,
            unsent: false,
        }
    }
    pub const CONNECT: Self = Self {
        code: "connect",
        unsent: true,
    };
    pub const BEFORE_TIMEOUT: Self = Self {
        code: "timeout_before_send",
        unsent: true,
    };
    pub const INVALID: Self = Self::new("invalid_request");
    pub const OVERLOAD: Self = Self::new("overloaded");
    pub const PROTOCOL: Self = Self::new("protocol");
    pub const IPC: Self = Self::new("ipc");
    pub const TIMEOUT: Self = Self::new("timeout");
}

#[derive(Deserialize, Eq, PartialEq)]
#[serde(rename_all = "lowercase")]
pub enum Op {
    Http,
    Ws,
    Health,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Query {
    v: u8,
    pub op: Op,
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub method: String,
    #[serde(default)]
    pub headers: Option<Vec<(String, String)>>,
    #[serde(default)]
    pub proxy: String,
    #[serde(default)]
    timeout_ms: u64,
    #[serde(default)]
    pub body_len: usize,
    #[serde(default)]
    pub compress: bool,
    #[serde(default)]
    pub scope: String,
}

impl Query {
    pub async fn read(reader: &mut ReadHalf<'_>) -> Result<Self> {
        let (tag, size) = frame_header(reader).await?;
        if tag != b'Q' || !(1..=MAX_META).contains(&size) {
            return Err(Failure::INVALID);
        }
        let bytes = payload(reader, size).await?;
        let q: Self = serde_json::from_slice(&bytes).map_err(|_| Failure::INVALID)?;
        if q.v != IPC_VERSION {
            return Err(Failure::new("unsupported_ipc"));
        }
        if q.body_len > MAX_REQUEST
            || q.op != Op::Http && q.body_len != 0
            || q.scope.len() > 256
            || q.headers.as_ref().is_some_and(|v| v.len() > 256)
        {
            return Err(Failure::INVALID);
        }
        Ok(q)
    }

    pub fn handshake_timeout(&self) -> Duration {
        match self.timeout_ms {
            0 => IO_LIMIT,
            ms => Duration::from_millis(ms.min(3_600_000)),
        }
    }
}

#[derive(Serialize)]
struct Head<'a> {
    v: u8,
    status: u16,
    headers: Vec<(&'a str, &'a str)>,
    protocol: &'a str,
    version: &'static str,
    build: &'static str,
    #[serde(flatten)]
    health: Option<crate::health::Health>,
}

pub async fn head(
    writer: &mut WriteHalf<'_>,
    status: StatusCode,
    headers: &HeaderMap,
    protocol: Option<Version>,
) -> Result<()> {
    let headers = headers
        .iter()
        .map(|(n, v)| Ok((n.as_str(), v.to_str().map_err(|_| Failure::PROTOCOL)?)))
        .collect::<Result<_>>()?;
    let protocol = match protocol {
        None => "ipc/1",
        Some(Version::HTTP_2) => "HTTP/2.0",
        Some(Version::HTTP_10) => "HTTP/1.0",
        Some(Version::HTTP_11) => "HTTP/1.1",
        _ => return Err(Failure::PROTOCOL),
    };
    json(
        writer,
        b'H',
        &Head {
            v: IPC_VERSION,
            status: status.as_u16(),
            headers,
            protocol,
            version: VERSION,
            build: BUILD,
            health: (protocol == "ipc/1").then(crate::health::Health::snapshot),
        },
    )
    .await
}

pub async fn json(writer: &mut WriteHalf<'_>, kind: u8, obj: &impl Serialize) -> Result<()> {
    let bytes = serde_json::to_vec(obj).map_err(|_| Failure::PROTOCOL)?;
    if bytes.len() > MAX_META {
        return Err(Failure::PROTOCOL);
    }
    frame(writer, kind, &bytes).await
}

pub async fn frame(writer: &mut WriteHalf<'_>, kind: u8, bytes: &[u8]) -> Result<()> {
    let mut header = [kind; 5];
    header[1..].copy_from_slice(&(bytes.len() as u32).to_be_bytes());
    timeout(IO_LIMIT, async {
        writer.write_all(&header).await?;
        writer.write_all(bytes).await
    })
    .await
    .map_err(|_| Failure::IPC)?
    .map_err(|_| Failure::IPC)
}

// Only a completed, eligible turn may get a success receipt. This is
// advisory after F. Never send a second terminal frame or log its content.
pub async fn turn_confirmed(reader: &mut ReadHalf<'_>, writer: &mut WriteHalf<'_>) -> bool {
    // Go verifies that F was the final worker frame. Its receipt is
    // exactly one empty K followed by EOF on this same Unix connection.
    timeout(Duration::from_secs(2), async {
        let mut ack = [0; 5];
        writer.shutdown().await.is_ok()
            && reader.read_exact(&mut ack).await.is_ok()
            && ack == [b'K', 0, 0, 0, 0]
            && matches!(reader.read(&mut [0]).await, Ok(0))
    })
    .await
    .unwrap_or(false)
}

async fn frame_header(reader: &mut ReadHalf<'_>) -> Result<(u8, usize)> {
    // A WebSocket can be idle for an arbitrary time. Start the frame timer only
    // when a new frame arrives. The query and HTTP body have an outer timer.
    let kind = reader.read_u8().await.map_err(|_| Failure::IPC)?;
    let size = timeout(IO_LIMIT, reader.read_u32())
        .await
        .map_err(|_| Failure::IPC)?
        .map_err(|_| Failure::IPC)?;
    Ok((kind, size as usize))
}

async fn payload(reader: &mut ReadHalf<'_>, size: usize) -> Result<Vec<u8>> {
    let mut buf = vec![0; size];
    timeout(IO_LIMIT, reader.read_exact(&mut buf))
        .await
        .map_err(|_| Failure::IPC)?
        .map_err(|_| Failure::IPC)?;
    Ok(buf)
}

// Bound declared lengths across connections, not only per request. Keep the
// reservation while the corresponding upstream write is in flight.
pub async fn data(
    reader: &mut ReadHalf<'_>,
    http_length: Option<usize>,
    budget: &Arc<Semaphore>,
) -> Result<(u8, Vec<u8>, OwnedSemaphorePermit)> {
    let (kind, size) = frame_header(reader).await?;
    let valid = match (http_length, kind) {
        (Some(n), b'B') => n == size,
        (None, b'B' | b'T') => true,
        (None, b'P' | b'A' | b'C') => size <= 125,
        _ => false,
    };
    if !valid || size > MAX_REQUEST {
        return Err(Failure::INVALID);
    }
    let reservation = budget
        .clone()
        .try_acquire_many_owned(size as u32)
        .map_err(|_| Failure::OVERLOAD)?;
    Ok((kind, payload(reader, size).await?, reservation))
}
