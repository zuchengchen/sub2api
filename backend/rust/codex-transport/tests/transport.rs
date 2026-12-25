//! End-to-end worker tests. No DNS or external peers are needed.
use std::{
    convert::Infallible,
    env, fs,
    os::unix::fs::{DirBuilderExt, PermissionsExt},
    path::PathBuf,
    process::{Child, Command},
    sync::{
        Arc,
        atomic::{AtomicUsize, Ordering},
    },
    time::Duration,
};

use bytes::Bytes;
use futures_util::{SinkExt, StreamExt};
use http::{Response, Version};
use http_body_util::{BodyExt, Full};
use hyper::{body::Incoming, service::service_fn};
use hyper_util::rt::{TokioExecutor, TokioIo};
use rcgen::{CertifiedKey, generate_simple_self_signed};
use rustls::{ServerConfig, pki_types::PrivatePkcs8KeyDer};
use serde_json::{Value, json};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream, UnixStream},
    time::{sleep, timeout},
};
use tokio_rustls::{TlsAcceptor, server::TlsStream};
use tungstenite::{
    Message, extensions::compression::deflate::DeflateConfig, protocol::WebSocketConfig,
};

const BIN: &str = env!("CARGO_BIN_EXE_codex-transport");
const LIMIT: Duration = Duration::from_secs(8);

struct Temp(PathBuf);
impl Temp {
    fn new() -> Self {
        static NEXT: AtomicUsize = AtomicUsize::new(0);
        let p = env::temp_dir().canonicalize().unwrap().join(format!(
            "cdx-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        fs::DirBuilder::new().mode(0o700).create(&p).unwrap();
        Self(p)
    }
    fn command(&self) -> Command {
        let mut cmd = Command::new(BIN);
        cmd.env_clear()
            .env("SUB2API_CODEX_RUST_SOCKET", self.0.join("s"))
            .env("SUB2API_CODEX_RUST_LOOPBACK_ONLY", "1");
        cmd
    }
}
impl Drop for Temp {
    fn drop(&mut self) {
        fs::remove_dir_all(&self.0).unwrap()
    }
}

struct Test {
    dir: Temp,
    process: Child,
    listener: TcpListener,
    acceptor: TlsAcceptor,
}

impl Test {
    async fn new(san: &str, h2: bool) -> Self {
        let dir = Temp::new();
        let CertifiedKey { cert, signing_key } =
            generate_simple_self_signed(vec![san.to_owned()]).unwrap();
        fs::write(dir.0.join("fixture.pem"), cert.pem()).unwrap();
        let mut config = ServerConfig::builder_with_provider(Arc::new(
            rustls::crypto::aws_lc_rs::default_provider(),
        ))
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_no_client_auth()
        .with_single_cert(
            vec![cert.der().clone()],
            PrivatePkcs8KeyDer::from(signing_key.serialize_der()).into(),
        )
        .unwrap();
        if h2 {
            config.alpn_protocols = vec![b"h2".to_vec()]
        }
        let mut child = dir
            .command()
            .env("CODEX_CA_CERTIFICATE", dir.0.join("fixture.pem"))
            .spawn()
            .unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        timeout(LIMIT, async {
            while !dir.0.join("s").exists() {
                assert!(child.try_wait().unwrap().is_none());
                sleep(Duration::from_millis(5)).await;
            }
        })
        .await
        .unwrap();
        Self {
            dir,
            process: child,
            listener,
            acceptor: TlsAcceptor::from(Arc::new(config)),
        }
    }
    async fn ipc(&self) -> UnixStream {
        UnixStream::connect(self.dir.0.join("s")).await.unwrap()
    }
    async fn start(&self, q: Value, body: &[u8]) -> UnixStream {
        let mut ipc = self.ipc().await;
        send(&mut ipc, b'Q', q.to_string().as_bytes()).await;
        if q["op"] == "http" {
            send(&mut ipc, b'B', body).await
        }
        ipc
    }
    fn request(&self, ws: bool) -> Value {
        let host = self.listener.local_addr().unwrap();
        let scheme = if ws { "wss" } else { "https" };
        json!({"v":1,"op":if ws{"ws"}else{"http"},"method":"GET",
          "url":format!("{scheme}://{host}/a?arg=x"),"timeout_ms":5000,
          "headers":[["version","0.180.0"]],"compress":ws,"scope":"opaque"})
    }
    async fn tls(&self) -> TlsStream<TcpStream> {
        timeout(LIMIT, async {
            self.acceptor
                .accept(self.listener.accept().await.unwrap().0)
                .await
                .unwrap()
        })
        .await
        .unwrap()
    }
}
impl Drop for Test {
    fn drop(&mut self) {
        let _ = self.process.kill();
        self.process.wait().unwrap();
    }
}
async fn send(io: &mut UnixStream, tag: u8, bytes: &[u8]) {
    io.write_u8(tag).await.unwrap();
    io.write_u32(bytes.len() as u32).await.unwrap();
    io.write_all(bytes).await.unwrap();
}
async fn recv(io: &mut UnixStream, want: u8) -> Vec<u8> {
    timeout(LIMIT, async {
        let tag = io.read_u8().await.unwrap();
        let len = io.read_u32().await.unwrap();
        assert!(len <= 16 << 20);
        let mut data = vec![0u8; len as usize];
        io.read_exact(&mut data).await.unwrap();
        assert_eq!(
            tag,
            want,
            "{}",
            String::from_utf8_lossy(&data[..data.len().min(160)])
        );
        data
    })
    .await
    .unwrap()
}
async fn meta(io: &mut UnixStream, tag: u8) -> Value {
    serde_json::from_slice(&recv(io, tag).await).unwrap()
}
async fn read_head<S: AsyncRead + Unpin>(input: &mut S) -> String {
    let mut data = Vec::new();
    while !data.ends_with(b"\r\n\r\n") {
        data.push(input.read_u8().await.unwrap());
        assert!(data.len() < 16 << 10);
    }
    String::from_utf8(data).unwrap()
}

#[test]
fn refuses_shared_directory_and_regular_file() {
    let d = Temp::new();
    fs::set_permissions(&d.0, fs::Permissions::from_mode(0o755)).unwrap();
    assert!(!d.command().output().unwrap().status.success());
    fs::set_permissions(&d.0, fs::Permissions::from_mode(0o700)).unwrap();
    fs::write(d.0.join("s"), "keep").unwrap();
    assert!(!d.command().output().unwrap().status.success());
    assert_eq!(fs::read_to_string(d.0.join("s")).unwrap(), "keep");
}

#[tokio::test]
async fn private_socket_version_and_limits() {
    let fixture = Test::new("localhost", false).await;
    let file = fixture.dir.0.join("s");
    assert_eq!(
        fs::metadata(file).unwrap().permissions().mode() & 0o777,
        0o600
    );
    assert!(!fixture.dir.command().output().unwrap().status.success());
    let mut stream = fixture.start(json!({"op":"health","v":1}), &[]).await;
    let health = meta(&mut stream, b'H').await;
    assert_eq!(health["v"], 1);
    assert_eq!(health["status"], 200);
    assert_eq!(health["version"], "0.180.0");
    assert!(!health["build"].as_str().unwrap().is_empty());
    let mut stream = fixture.start(json!({"op":"health","v":2}), &[]).await;
    assert_eq!(meta(&mut stream, b'E').await["code"], "unsupported_ipc");
    let mut stream = fixture.ipc().await;
    stream.write_all(&[b'Q', 0, 2, 0, 1]).await.unwrap();
    assert_eq!(meta(&mut stream, b'E').await["code"], "invalid_request");
}

#[tokio::test]
async fn http_stream_first_chunk_arrives_before_end() {
    let fixture = Test::new("127.0.0.1", false).await;
    let mut q = fixture.request(false);
    q["body_len"] = json!(4);
    q["method"] = json!("POST");
    let mut stream = fixture.start(q, b"data").await;
    let mut peer = fixture.tls().await;
    let head = read_head(&mut peer).await;
    assert!(head.starts_with("POST /a?arg=x HTTP/1.1\r\n"));
    assert!(head.contains("version: 0.180.0\r\n"));
    assert_eq!(peer.read_u32().await.unwrap(), u32::from_be_bytes(*b"data"));
    peer.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n3\r\none\r\n").await.unwrap();
    assert_eq!(meta(&mut stream, b'H').await["status"], 200);
    assert_eq!(recv(&mut stream, b'D').await, b"one");
    peer.write_all(b"3\r\ntwo\r\n0\r\n\r\n").await.unwrap();
    assert_eq!(recv(&mut stream, b'D').await, b"two");
    assert!(recv(&mut stream, b'F').await.is_empty());
}

#[tokio::test]
async fn http_implicit_retry_redirect_and_decompression_are_disabled() {
    let fixture = Test::new("127.0.0.1", false).await;
    let mut stream = fixture.start(fixture.request(false), &[]).await;
    let mut peer = fixture.tls().await;
    read_head(&mut peer).await;
    let reply = format!(
        "HTTP/1.1 302 Found\r\nLocation: https://{}/other\r\nContent-Encoding: gzip\r\nContent-Length: 3\r\n\r\nraw",
        fixture.listener.local_addr().unwrap()
    );
    peer.write_all(reply.as_bytes()).await.unwrap();
    assert_eq!(meta(&mut stream, b'H').await["status"], 302);
    assert_eq!(recv(&mut stream, b'D').await, b"raw");
    assert!(recv(&mut stream, b'F').await.is_empty());
    let mut stream = fixture.start(fixture.request(false), &[]).await;
    let mut peer = fixture.tls().await;
    let head = read_head(&mut peer).await;
    assert!(head.starts_with("GET /a?arg=x "));
    drop(peer);
    assert_eq!(meta(&mut stream, b'E').await["unsent"], false);
    assert!(
        timeout(Duration::from_millis(100), fixture.listener.accept())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn rustls_rejects_mismatched_san() {
    let fixture = Test::new("wrong.example", false).await;
    let mut stream = fixture.start(fixture.request(false), &[]).await;
    let (raw, _) = fixture.listener.accept().await.unwrap();
    assert!(fixture.acceptor.accept(raw).await.is_err());
    assert_eq!(
        meta(&mut stream, b'E').await,
        json!({"code":"tls","unsent":false})
    );
}

#[tokio::test]
async fn h2_negotiates_and_streams() {
    let fixture = Test::new("127.0.0.1", true).await;
    let mut q = fixture.request(false);
    // Business requests must release the entire driver on completion.
    q["scope"] = json!("");
    q["body_len"] = json!(3);
    q["method"] = json!("POST");
    let mut stream = fixture.start(q, b"abc").await;
    let peer = fixture.tls().await;
    assert_eq!(peer.get_ref().1.alpn_protocol(), Some(b"h2".as_slice()));
    let server = tokio::spawn(async move {
        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
            .serve_connection(
                TokioIo::new(peer),
                service_fn(|req: http::Request<Incoming>| async move {
                    assert_eq!(req.version(), Version::HTTP_2);
                    assert_eq!(req.method(), "POST");
                    assert!(req.uri().authority().is_some());
                    assert_eq!(
                        req.into_body().collect().await.unwrap().to_bytes(),
                        b"abc".as_slice()
                    );
                    Ok::<_, Infallible>(Response::new(Full::new(Bytes::from_static(b"reply"))))
                }),
            )
            .await;
    });
    assert_eq!(meta(&mut stream, b'H').await["protocol"], "HTTP/2.0");
    assert_eq!(recv(&mut stream, b'D').await, b"reply");
    assert!(recv(&mut stream, b'F').await.is_empty());
    timeout(LIMIT, server).await.unwrap().unwrap();
}

#[tokio::test]
async fn websocket_preserves_application_header_order_at_the_peer() {
    for count in [1, 4, 5, 6, 15] {
        let fixture = Test::new("127.0.0.1", false).await;
        let mut q = fixture.request(true);
        let names: Vec<_> = (0..count).map(|i| format!("x-test-{i}")).collect();
        q["headers"] = json!(
            names
                .iter()
                .map(|name| [name.as_str(), "v"])
                .collect::<Vec<_>>()
        );
        let _ipc = fixture.start(q, &[]).await;
        let mut peer = fixture.tls().await;
        let head = timeout(LIMIT, read_head(&mut peer)).await.unwrap();
        let wire: Vec<_> = head
            .lines()
            .filter_map(|line| line.split_once(':').map(|(key, _)| key.to_lowercase()))
            .collect();
        let mut expected = vec![
            "host",
            "connection",
            "upgrade",
            "sec-websocket-version",
            "sec-websocket-key",
        ];
        expected.extend(names.iter().map(String::as_str));
        expected.push("sec-websocket-extensions");
        assert_eq!(wire, expected);
    }
}

#[tokio::test]
async fn websocket_deflate_control_and_message_ack() {
    let fixture = Test::new("127.0.0.1", false).await;
    let mut stream = fixture.start(fixture.request(true), &[]).await;
    let peer = fixture.tls().await;
    let mut config = WebSocketConfig::default();
    config.extensions.permessage_deflate = Some(DeflateConfig::default());
    let mut ws = tokio_tungstenite::accept_async_with_config(peer, Some(config))
        .await
        .unwrap();
    let head = meta(&mut stream, b'H').await;
    assert_eq!(head["status"], 101);
    assert!(
        head["headers"]
            .as_array()
            .unwrap()
            .iter()
            .any(|pair| pair[0] == "sec-websocket-extensions")
    );
    let outgoing = format!("{}界", "x".repeat((1 << 20) - 1));
    send(&mut stream, b'T', outgoing.as_bytes()).await;
    assert_eq!(ws.next().await.unwrap().unwrap(), Message::text(outgoing));
    assert!(recv(&mut stream, b'W').await.is_empty());
    ws.send(Message::Ping(Bytes::from_static(b"test")))
        .await
        .unwrap();
    assert_eq!(recv(&mut stream, b'P').await, b"test");
    assert_eq!(
        timeout(LIMIT, ws.next()).await.unwrap().unwrap().unwrap(),
        Message::Pong(Bytes::from_static(b"test"))
    );
    send(&mut stream, b'B', b"raw").await;
    assert_eq!(
        ws.next().await.unwrap().unwrap(),
        Message::binary(b"raw".to_vec())
    );
    assert!(recv(&mut stream, b'W').await.is_empty());
    ws.send(Message::text("reply")).await.unwrap();
    assert_eq!(recv(&mut stream, b'T').await, b"reply");
    ws.send(Message::Close(None)).await.unwrap();
    assert!(recv(&mut stream, b'C').await.is_empty());
    assert_eq!(ws.next().await.unwrap().unwrap(), Message::Close(None));
}

#[tokio::test]
async fn ws_rejection_reads_entire_body_across_tls_records() {
    let fixture = Test::new("127.0.0.1", false).await;
    let mut stream = fixture.start(fixture.request(true), &[]).await;
    let mut peer = fixture.tls().await;
    read_head(&mut peer).await;
    peer.write_all(b"HTTP/1.1 403 Forbidden\r\nTransfer-Encoding: chunked\r\n\r\n5\r\na")
        .await
        .unwrap();
    assert_eq!(meta(&mut stream, b'H').await["status"], 403);
    peer.write_all(b"bcde\r\n0\r\n\r\n").await.unwrap();
    assert_eq!(recv(&mut stream, b'D').await, b"abcde");
    assert!(recv(&mut stream, b'F').await.is_empty());
}

#[tokio::test]
async fn ipc_disconnect_cancels_active_stream() {
    let fixture = Test::new("127.0.0.1", false).await;
    let mut stream = fixture.start(fixture.request(false), &[]).await;
    let mut peer = fixture.tls().await;
    read_head(&mut peer).await;
    peer.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 128\r\n\r\n")
        .await
        .unwrap();
    assert_eq!(meta(&mut stream, b'H').await["status"], 200);
    drop(stream);
    assert!(timeout(LIMIT, peer.read_u8()).await.unwrap().is_err());
}

#[tokio::test]
async fn proxy_destination_and_authentication_are_scoped() {
    let fixture = Test::new("127.0.0.1", false).await;
    let proxy = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let mut q = fixture.request(false);
    q["proxy"] = json!(format!("http://test:user@{}", proxy.local_addr().unwrap()));
    let mut stream = fixture.start(q, &[]).await;
    let (mut p, _) = timeout(LIMIT, proxy.accept()).await.unwrap().unwrap();
    let head = read_head(&mut p).await;
    assert!(head.starts_with(&format!(
        "CONNECT {} HTTP/1.1\r\n",
        fixture.listener.local_addr().unwrap()
    )));
    assert!(head.contains("Proxy-Authorization: Basic dGVzdDp1c2Vy\r\n"));
    p.write_all(b"HTTP/1.1 200 Connection established\r\n\r\n")
        .await
        .unwrap();
    let mut peer = fixture.acceptor.accept(p).await.unwrap();
    let head = read_head(&mut peer).await;
    assert!(!head.to_lowercase().contains("proxy-authorization"));
    peer.write_all(b"HTTP/1.1 204 No Content\r\n\r\n")
        .await
        .unwrap();
    assert_eq!(meta(&mut stream, b'H').await["status"], 204);
    assert!(recv(&mut stream, b'F').await.is_empty());
}

#[tokio::test]
async fn websocket_client_wire_has_one_mib_masked_fragments_and_one_receipt() {
    const MIB: usize = 1 << 20;
    let fixture = Test::new("127.0.0.1", false).await;
    let mut q = fixture.request(true);
    q["compress"] = json!(false);
    let mut ipc = fixture.start(q, &[]).await;
    let mut socket = tokio_tungstenite::accept_async(fixture.tls().await)
        .await
        .unwrap();
    assert_eq!(meta(&mut ipc, b'H').await["status"], 101);
    // Split inside a multibyte character and end two bytes into fragment #3.
    let outgoing = format!("{}界{}", "x".repeat(MIB - 1), "z".repeat(MIB));
    send(&mut ipc, b'T', outgoing.as_bytes()).await;
    let peer = socket.get_mut();
    timeout(LIMIT, async {
        for (i, part) in outgoing.as_bytes().chunks(MIB).enumerate() {
            let flags = peer.read_u8().await.unwrap();
            assert_eq!(flags, [0x01, 0x00, 0x80][i]);
            let length = peer.read_u8().await.unwrap();
            assert_ne!(length & 0x80, 0, "client mask");
            let n = match length & 0x7f {
                127 => peer.read_u64().await.unwrap(),
                126 => u64::from(peer.read_u16().await.unwrap()),
                n => u64::from(n),
            };
            assert_eq!(n, part.len() as u64);
            let mut mask = [0; 4];
            peer.read_exact(&mut mask).await.unwrap();
            let mut piece = vec![0; part.len()];
            peer.read_exact(&mut piece).await.unwrap();
            for (idx, value) in piece.iter_mut().enumerate() {
                *value ^= mask[idx % 4];
            }
            assert!(piece == part);
        }
    })
    .await
    .unwrap();
    assert!(recv(&mut ipc, b'W').await.is_empty());
    socket.send(Message::text("ok")).await.unwrap();
    assert_eq!(recv(&mut ipc, b'T').await, b"ok");
}

async fn health(fixture: &Test) -> Value {
    let mut ipc = fixture.start(json!({"op":"health","v":1}), &[]).await;
    meta(&mut ipc, b'H').await
}

#[tokio::test]
async fn health_counts_only_other_connections_and_releases_on_cancel() {
    let fixture = Test::new("127.0.0.1", false).await;
    let baseline = health(&fixture).await;
    assert_eq!(baseline["queued"], 0);
    assert_eq!(baseline["active_http"], 0);
    assert_eq!(baseline["active_ws"], 0);
    assert!(baseline["resident_bytes"].as_u64().unwrap() > 0);
    let fds = baseline["fd_count"].as_u64().unwrap();
    assert!(fds > 0);
    let accepted = fixture.ipc().await;
    let http = fixture.start(fixture.request(false), &[]).await;
    let mut h1 = fixture.tls().await;
    read_head(&mut h1).await;
    let ws = fixture.start(fixture.request(true), &[]).await;
    let mut wss = fixture.tls().await;
    read_head(&mut wss).await;
    let snapshot = health(&fixture).await;
    assert_eq!(snapshot["queued"], 1);
    assert_eq!(snapshot["active_http"], 1);
    assert_eq!(snapshot["active_ws"], 1);
    assert!(snapshot["fd_count"].as_u64().unwrap() >= fds + 5);
    drop((accepted, http, ws));
    timeout(LIMIT, async {
        loop {
            let current = health(&fixture).await;
            if current["fd_count"].as_u64().unwrap() <= fds
                && current["queued"] == 0
                && current["active_http"] == 0
                && current["active_ws"] == 0
            {
                break;
            }
            sleep(Duration::from_millis(5)).await;
        }
    })
    .await
    .unwrap();
}

async fn check_h2(ipc: &mut UnixStream, label: &[u8]) {
    let header = meta(ipc, b'H').await;
    assert_eq!(header["protocol"], "HTTP/2.0");
    assert!(header.get("resident_bytes").is_none());
    assert_eq!(recv(ipc, b'D').await, label);
    assert!(recv(ipc, b'F').await.is_empty());
}

fn h2_peer(
    peer: TlsStream<TcpStream>,
    label: &'static [u8],
    requests: Arc<AtomicUsize>,
) -> tokio::task::JoinHandle<()> {
    tokio::spawn(async move {
        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
            .serve_connection(
                TokioIo::new(peer),
                service_fn(move |req: http::Request<Incoming>| {
                    let count = requests.clone();
                    async move {
                        assert_eq!(req.version(), Version::HTTP_2);
                        assert!(!req.headers().contains_key("proxy-authorization"));
                        let slow = req.uri().path() == "/slow";
                        let _ = req.into_body().collect().await.unwrap();
                        count.fetch_add(1, Ordering::SeqCst);
                        if slow {
                            std::future::pending::<()>().await;
                        }
                        Ok::<_, Infallible>(Response::new(Full::new(Bytes::from_static(label))))
                    }
                }),
            )
            .await;
    })
}

async fn wait_count(count: &AtomicUsize, value: usize) {
    timeout(LIMIT, async {
        while count.load(Ordering::SeqCst) < value {
            sleep(Duration::from_millis(5)).await;
        }
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn h2_concurrent_multiplex_cancel_and_reuse() {
    let fixture = Test::new("127.0.0.1", true).await;
    let mut slow_query = fixture.request(false);
    slow_query["url"] = json!(format!(
        "https://{}/slow",
        fixture.listener.local_addr().unwrap()
    ));
    let slow = fixture.start(slow_query, &[]).await;
    let mut fast = fixture.start(fixture.request(false), &[]).await;
    let count = Arc::new(AtomicUsize::new(0));
    let server = h2_peer(fixture.tls().await, b"one", count.clone());
    wait_count(&count, 2).await;
    check_h2(&mut fast, b"one").await;
    drop(slow);
    let mut next = fixture.start(fixture.request(false), &[]).await;
    check_h2(&mut next, b"one").await;
    assert_eq!(count.load(Ordering::SeqCst), 3);
    assert!(
        timeout(Duration::from_millis(100), fixture.listener.accept())
            .await
            .is_err()
    );
    server.abort();
}

#[tokio::test]
async fn turn_h1_scopes_on_custom_h2_never_multiplex_responses() {
    let fixture = Test::new("127.0.0.1", true).await;
    for scope in [
        format!("turn-h1-v1:{}", "ab".repeat(32)),
        "turn-h1-v1:bad".into(),
    ] {
        let mut query = fixture.request(false);
        query["method"] = json!("POST");
        query["url"] = json!(format!(
            "https://{}/backend-api/codex/responses",
            fixture.listener.local_addr().unwrap()
        ));
        query["scope"] = json!(scope);
        let count = Arc::new(AtomicUsize::new(0));
        let mut first = fixture.start(query.clone(), &[]).await;
        let one = h2_peer(fixture.tls().await, b"first", count.clone());
        check_h2(&mut first, b"first").await;
        let mut next = fixture.start(query, &[]).await;
        let two = h2_peer(fixture.tls().await, b"next", count.clone());
        check_h2(&mut next, b"next").await;
        assert_eq!(count.load(Ordering::SeqCst), 2);
        one.abort();
        two.abort();
    }
}

#[tokio::test]
async fn h2_authority_scope_credential_proxy_and_unscoped_isolation() {
    let fixture = Test::new("127.0.0.1", true).await;
    let count = Arc::new(AtomicUsize::new(0));
    let mut base = fixture.request(false);
    base["headers"] = json!([["authorization", "Bearer fixture-a"]]);
    let mut first = fixture.start(base.clone(), &[]).await;
    let one = h2_peer(fixture.tls().await, b"base", count.clone());
    check_h2(&mut first, b"base").await;
    let mut alt = base.clone();
    alt["scope"] = json!("another-scope");
    let mut alt_ipc = fixture.start(alt, &[]).await;
    let two = h2_peer(fixture.tls().await, b"scope", count.clone());
    check_h2(&mut alt_ipc, b"scope").await;
    let mut changed = base.clone();
    changed["headers"] = json!([["authorization", "Bearer fixture-b"]]);
    let mut changed_ipc = fixture.start(changed, &[]).await;
    let three = h2_peer(fixture.tls().await, b"new-auth", count.clone());
    check_h2(&mut changed_ipc, b"new-auth").await;
    let other = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let mut other_q = base.clone();
    other_q["url"] = json!(format!("https://{}/a", other.local_addr().unwrap()));
    let mut other_ipc = fixture.start(other_q, &[]).await;
    let raw = timeout(LIMIT, other.accept()).await.unwrap().unwrap().0;
    let four = h2_peer(
        fixture.acceptor.accept(raw).await.unwrap(),
        b"authority",
        count.clone(),
    );
    check_h2(&mut other_ipc, b"authority").await;
    let proxy = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let mut proxied = base.clone();
    proxied["proxy"] = json!(format!(
        "http://proxy-user:test@{}",
        proxy.local_addr().unwrap()
    ));
    let mut proxy_ipc = fixture.start(proxied.clone(), &[]).await;
    let mut tunnel = timeout(LIMIT, proxy.accept()).await.unwrap().unwrap().0;
    let connect = read_head(&mut tunnel).await;
    assert!(!connect.contains("Bearer"));
    assert!(connect.contains("Proxy-Authorization: Basic "));
    tunnel.write_all(b"HTTP/1.1 200 OK\r\n\r\n").await.unwrap();
    let five = h2_peer(
        fixture.acceptor.accept(tunnel).await.unwrap(),
        b"proxy",
        count.clone(),
    );
    check_h2(&mut proxy_ipc, b"proxy").await;
    let mut proxy_reuse = fixture.start(proxied.clone(), &[]).await;
    check_h2(&mut proxy_reuse, b"proxy").await;
    proxied["proxy"] = json!(format!("http://other:test@{}", proxy.local_addr().unwrap()));
    let mut denied = fixture.start(proxied, &[]).await;
    let mut tunnel = timeout(LIMIT, proxy.accept()).await.unwrap().unwrap().0;
    read_head(&mut tunnel).await;
    tunnel
        .write_all(b"HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
        .await
        .unwrap();
    assert_eq!(
        meta(&mut denied, b'E').await,
        json!({"code":"proxy","unsent":false})
    );
    let mut business = base.clone();
    business["scope"] = json!("");
    for _ in 0..2 {
        let mut ipc = fixture.start(business.clone(), &[]).await;
        let peer = h2_peer(fixture.tls().await, b"single", count.clone());
        check_h2(&mut ipc, b"single").await;
        timeout(LIMIT, peer).await.unwrap().unwrap();
    }
    let mut again = fixture.start(base, &[]).await;
    check_h2(&mut again, b"base").await;
    assert_eq!(count.load(Ordering::SeqCst), 9);
    for task in [one, two, three, four, five] {
        task.abort();
    }
}

#[tokio::test]
async fn h2_post_disconnect_after_receipt_never_replays() {
    let fixture = Test::new("127.0.0.1", true).await;
    let count = Arc::new(AtomicUsize::new(0));
    let mut query = fixture.request(false);
    query["url"] = json!(format!(
        "https://{}/slow",
        fixture.listener.local_addr().unwrap()
    ));
    query["method"] = json!("POST");
    query["body_len"] = json!(4);
    let mut ipc = fixture.start(query, b"data").await;
    let server = h2_peer(fixture.tls().await, b"unused", count.clone());
    wait_count(&count, 1).await;
    server.abort();
    let err = meta(&mut ipc, b'E').await;
    assert_eq!(err["unsent"], false);
    assert_eq!(count.load(Ordering::SeqCst), 1);
    assert!(
        timeout(Duration::from_millis(100), fixture.listener.accept())
            .await
            .is_err()
    );
}

#[test]
fn configured_unreadable_or_malformed_trust_fails_before_listening() {
    let dir = Temp::new();
    let path = dir.0.join("bad.pem");
    for data in [
        "",
        "-----BEGIN CERTIFICATE-----\ninvalid\n-----END CERTIFICATE-----\n",
    ] {
        fs::write(&path, data).unwrap();
        let result = dir
            .command()
            .env("CODEX_CA_CERTIFICATE", &path)
            .output()
            .unwrap();
        assert!(!result.status.success());
        assert!(!dir.0.join("s").exists());
        assert!(!String::from_utf8_lossy(&result.stderr).contains("bad.pem"));
    }
    let result = dir
        .command()
        .env("SSL_CERT_FILE", dir.0.join("missing"))
        .output()
        .unwrap();
    assert!(!result.status.success());
}

#[tokio::test]
async fn untrusted_same_name_certificate_cannot_read_credentials() {
    let fixture = Test::new("127.0.0.1", false).await;
    let other = Test::new("127.0.0.1", false).await;
    for ws in [true, false] {
        let mut query = fixture.request(ws);
        query["headers"] = json!([["authorization", "Bearer fixture-private"]]);
        let mut ipc = fixture.start(query, &[]).await;
        let raw = timeout(LIMIT, fixture.listener.accept())
            .await
            .unwrap()
            .unwrap()
            .0;
        assert!(other.acceptor.accept(raw).await.is_err());
        assert_eq!(
            meta(&mut ipc, b'E').await,
            json!({"code":"tls","unsent":false})
        );
    }
}

#[tokio::test]
async fn policy_errors_do_not_echo_credential_headers_or_dial() {
    let fixture = Test::new("127.0.0.1", false).await;
    for fields in [
        json!([["proxy-authorization", "fixture-private"]]),
        json!([
            ["Authorization", "first"],
            ["authorization", "fixture-private"]
        ]),
        json!([["Version", "0.1.0"]]),
        json!([["Cookie", "fixture-private\r\nX-Invalid: header"]]),
        json!([["transfer-encoding", "chunked"]]),
        json!([["Host", "other.example"]]),
    ] {
        let mut query = fixture.request(false);
        query["headers"] = fields;
        let mut ipc = fixture.ipc().await;
        send(&mut ipc, b'Q', query.to_string().as_bytes()).await;
        assert_eq!(
            meta(&mut ipc, b'E').await,
            json!({"code":"policy","unsent":false})
        );
    }
    let mut query = fixture.request(false);
    query["proxy"] = json!("http://fixture-user:fixture-pass@outside.invalid/");
    let mut ipc = fixture.start(query, &[]).await;
    assert_eq!(
        meta(&mut ipc, b'E').await,
        json!({"code":"policy","unsent":false})
    );
    assert!(
        timeout(Duration::from_millis(100), fixture.listener.accept())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn truncated_http_and_ws_rejections_have_no_end_marker() {
    let fixture = Test::new("127.0.0.1", false).await;
    for ws in [false, true] {
        let mut ipc = fixture.start(fixture.request(ws), &[]).await;
        let mut peer = fixture.tls().await;
        read_head(&mut peer).await;
        peer.write_all(b"HTTP/1.1 503 Unavailable\r\nContent-Length: 10\r\n\r\nx")
            .await
            .unwrap();
        assert_eq!(meta(&mut ipc, b'H').await["status"], 503);
        if !ws {
            assert_eq!(recv(&mut ipc, b'D').await, b"x");
        }
        peer.shutdown().await.unwrap();
        let code = if ws {
            "ws_rejection_incomplete"
        } else {
            "http_body"
        };
        assert_eq!(
            meta(&mut ipc, b'E').await,
            json!({"code":code,"unsent":false})
        );
        assert_eq!(ipc.read(&mut [0u8]).await.unwrap(), 0);
    }
}

#[tokio::test]
async fn socks_authenticated_route_rejects_downgrade_and_never_forwards_proxy_auth() {
    let fixture = Test::new("127.0.0.1", false).await;
    let proxy = TcpListener::bind("127.0.0.1:0").await.unwrap();
    for (scheme, downgrade) in [("socks5h", true), ("socks5", false)] {
        let mut query = fixture.request(false);
        query["proxy"] = json!(format!(
            "{scheme}://a:b%40c@{}",
            proxy.local_addr().unwrap()
        ));
        let mut ipc = fixture.start(query, &[]).await;
        let mut p = timeout(LIMIT, proxy.accept()).await.unwrap().unwrap().0;
        let mut auth = [0u8; 3];
        p.read_exact(&mut auth).await.unwrap();
        assert_eq!(auth, [5, 1, 2]);
        if downgrade {
            p.write_all(&[5, 0]).await.unwrap();
            assert_eq!(
                meta(&mut ipc, b'E').await,
                json!({"code":"proxy","unsent":false})
            );
            assert_eq!(p.read(&mut [0u8]).await.unwrap(), 0);
            continue;
        }
        p.write_all(&[5, 2]).await.unwrap();
        let mut credentials = [0u8; 7];
        p.read_exact(&mut credentials).await.unwrap();
        assert_eq!(&credentials, b"\x01\x01a\x03b@c");
        p.write_all(&[1, 0]).await.unwrap();
        let mut dest = [0u8; 8];
        p.read_exact(&mut dest).await.unwrap();
        assert_eq!(dest, [5, 1, 0, 1, 127, 0, 0, 1]);
        assert_eq!(
            p.read_u16().await.unwrap(),
            fixture.listener.local_addr().unwrap().port()
        );
        p.write_all(&[5, 0, 0, 1, 127, 0, 0, 1, 0, 0])
            .await
            .unwrap();
        let mut tunnel = fixture.acceptor.accept(p).await.unwrap();
        let head = read_head(&mut tunnel).await;
        assert!(!head.contains("b@c") && !head.contains("proxy-authorization"));
        tunnel
            .write_all(b"HTTP/1.1 204 No Content\r\n\r\n")
            .await
            .unwrap();
        assert_eq!(meta(&mut ipc, b'H').await["status"], 204);
        assert!(recv(&mut ipc, b'F').await.is_empty());
    }
    assert!(
        timeout(Duration::from_millis(100), fixture.listener.accept())
            .await
            .is_err()
    );
}
