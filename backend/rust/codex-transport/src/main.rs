//! Private Codex network worker. Go owns routing, budgeting and authorization.
#![forbid(unsafe_code)]

mod health;
mod http;
mod ipc;
mod network;
mod pool;
mod reject;
mod ws;

use std::{
    env, fs, io,
    os::unix::fs::{FileTypeExt, MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
    sync::Arc,
    time::Duration,
};

use ::http::{HeaderMap, StatusCode};
use tokio::{
    io::AsyncReadExt,
    net::{
        UnixListener, UnixStream,
        unix::{ReadHalf, WriteHalf},
    },
    signal::unix::{SignalKind, signal},
    sync::Semaphore,
    task::JoinSet,
    time::{Instant, timeout, timeout_at},
};

use ipc::{Failure, Op, Query};
use network::Network;

const DEFAULT_SOCKET: &str = "/run/sub2api-codex/transport.sock";
const PRIVATE_DIR: u32 = 0o700;
const REQUEST_BUDGET: usize = 512 << 20;

#[tokio::main(worker_threads = 2)]
async fn main() -> std::process::ExitCode {
    if env::args_os().nth(1).is_some_and(|arg| arg == "--version") {
        println!("{} codex={} ipc=1", ipc::BUILD, ipc::VERSION);
        return std::process::ExitCode::SUCCESS;
    }
    // Panic and transport diagnostics must not echo request headers or secrets.
    std::panic::set_hook(Box::new(|_| eprintln!("codex-transport: task panicked")));
    if let Err(err) = serve().await {
        eprintln!("codex-transport: unavailable ({:?})", err.kind());
        return std::process::ExitCode::FAILURE;
    }
    std::process::ExitCode::SUCCESS
}

fn max_connections() -> io::Result<usize> {
    let Some(raw) = env::var_os("SUB2API_CODEX_RUST_MAX_INFLIGHT") else {
        return Ok(1024);
    };
    raw.to_str()
        .and_then(|s| s.parse().ok())
        .filter(|n| (1..=8192).contains(n))
        .ok_or(io::ErrorKind::InvalidInput.into())
}

struct SocketFile(PathBuf);

impl Drop for SocketFile {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.0);
    }
}

async fn bind(path: &Path) -> io::Result<(UnixListener, SocketFile)> {
    let dir = path.parent().ok_or(io::ErrorKind::InvalidInput)?;
    let uid = rustix::process::geteuid().as_raw();
    let meta = fs::symlink_metadata(dir)?;
    if !path.is_absolute()
        || !meta.is_dir()
        || meta.uid() != uid
        || meta.mode() & 0o777 != PRIVATE_DIR
        || fs::canonicalize(dir)? != dir
    {
        return Err(io::ErrorKind::PermissionDenied.into());
    }
    match fs::symlink_metadata(path) {
        Ok(info) if info.file_type().is_socket() && info.uid() == uid => {
            match UnixStream::connect(path).await {
                Err(e) if e.kind() == io::ErrorKind::ConnectionRefused => fs::remove_file(path)?,
                _ => return Err(io::ErrorKind::AddrInUse.into()),
            }
        }
        Ok(_) => return Err(io::ErrorKind::AlreadyExists.into()),
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        Err(e) => return Err(e),
    }
    let listener = UnixListener::bind(path)?;
    let file = SocketFile(path.to_path_buf());
    fs::set_permissions(path, fs::Permissions::from_mode(0o600))?;
    Ok((listener, file))
}

async fn serve() -> io::Result<()> {
    let loopback = match env::var("SUB2API_CODEX_RUST_LOOPBACK_ONLY") {
        Ok(s) if s == "1" => true,
        Ok(s) if s == "0" => false,
        Err(env::VarError::NotPresent) => false,
        _ => return Err(io::ErrorKind::InvalidInput.into()),
    };
    let transport = Arc::new(Network::load(loopback)?);
    let max = max_connections()?;
    let budget = Arc::new(Semaphore::new(REQUEST_BUDGET));
    let path = PathBuf::from(
        env::var_os("SUB2API_CODEX_RUST_SOCKET").unwrap_or_else(|| DEFAULT_SOCKET.into()),
    );
    let (listener, _guard) = bind(&path).await?;
    let mut shutdown = signal(SignalKind::terminate())?;
    let mut interrupt = signal(SignalKind::interrupt())?;
    let mut tasks = JoinSet::new();
    let mut sweep = tokio::time::interval(Duration::from_secs(15));
    loop {
        tokio::select! {
            biased;
            _ = shutdown.recv() => break,
            _ = interrupt.recv() => break,
            _ = sweep.tick() => transport.pool.sweep(),
            Some(_) = tasks.join_next(), if !tasks.is_empty() => {},
            accepted = listener.accept() => {
                let (mut socket,_) = accepted?;
                if socket.peer_cred().ok().map(|cred| cred.uid()) != Some(rustix::process::geteuid().as_raw()) {
                    continue;
                }
                if tasks.len()>=max {
                    let _ = timeout(Duration::from_millis(50),ipc::json(&mut socket.split().1,b'E',&Failure::OVERLOAD)).await;
                    continue;
                }
                let transport = transport.clone();
                let budget = budget.clone();
                let queued = health::Ticket::new(&health::QUEUED);
                tasks.spawn(async move {
                    let (mut reader, mut writer) = socket.split();
                    if let Err(err) = dispatch(&mut reader,&mut writer,&transport,&budget,queued).await
                        && err.code != Failure::IPC.code
                    {
                        let _ = ipc::json(&mut writer,b'E',&err).await;
                    }
                });
            }
        }
    }
    drop(listener);
    let _ = timeout(Duration::from_secs(30), async {
        while tasks.join_next().await.is_some() {}
    })
    .await;
    tasks.shutdown().await;
    Ok(())
}

async fn dispatch(
    reader: &mut ReadHalf<'_>,
    writer: &mut WriteHalf<'_>,
    net: &Network,
    budget: &Arc<Semaphore>,
    queued: health::Ticket,
) -> ipc::Result<()> {
    let q = timeout(Duration::from_secs(30), Query::read(reader))
        .await
        .map_err(|_| Failure::IPC)??;
    if q.op == Op::Health {
        drop(queued);
        return ipc::head(writer, StatusCode::OK, &HeaderMap::new(), None).await;
    }
    let req = net.validate(&q)?;
    let _active = health::Ticket::new(if q.op == Op::Http {
        &health::ACTIVE_HTTP
    } else {
        &health::ACTIVE_WS
    });
    drop(queued);
    let body = if q.op == Op::Http {
        Some(
            timeout(
                Duration::from_secs(30),
                ipc::data(reader, Some(q.body_len), budget),
            )
            .await
            .map_err(|_| Failure::IPC)??,
        )
    } else {
        None
    };
    let deadline = Instant::now() + q.handshake_timeout();
    if let Some((_, body, permit)) = body {
        let conn = tokio::select! {
            biased;
            _ = reader.read_u8() => return Err(Failure::IPC),
            result = timeout_at(deadline, net.pool.connection(net, &req, &q)) => result.map_err(|_|Failure::BEFORE_TIMEOUT)??,
        };
        drop(q);
        let candidate = tokio::select! {
            biased;
            _ = reader.read_u8() => return Err(Failure::IPC),
            result = http::relay(writer, conn, req, body, permit, deadline) => result?,
        };
        // An early disconnect, cancellation or failed relay drops the
        // exclusive lease. Only a post-F confirmation can put it back.
        if let Some(conn) = candidate
            && ipc::turn_confirmed(reader, writer).await
        {
            net.pool.confirmed_turn(conn);
        }
        Ok(())
    } else {
        let mut stream = tokio::select! {
            biased;
            _ = reader.read_u8() => return Err(Failure::IPC),
            result = timeout_at(deadline, net.connect(&req,&q)) => result.map_err(|_|Failure::BEFORE_TIMEOUT)??,
        };
        let compress = q.compress;
        drop(q);
        ws::relay(reader, writer, &mut stream, req, compress, budget, deadline).await
    }
}
