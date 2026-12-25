//! Exercise dispatch, the cancellation select, Hyper and IPC over real
//! loopback TLS. Model the two trust policies with private in-memory roots.
use std::{sync::Arc, time::Duration};

use rcgen::{CertifiedKey, generate_simple_self_signed};
use rustls::{RootCertStore, ServerConfig, pki_types::PrivatePkcs8KeyDer};
use serde_json::{Value, json};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream, UnixStream},
    sync::Semaphore,
    task::JoinHandle,
    time::timeout,
};
use tokio_rustls::{TlsAcceptor, server::TlsStream};

use super::Network;
use crate::{dispatch, health, ipc};

const LIMIT: Duration = Duration::from_secs(8);
const COMPLETE: &[u8] = b"data: {\"type\":\"response.completed\"}\n\n";
const ACK: &[u8] = &[b'K', 0, 0, 0, 0];

struct Fixture {
    net: Arc<Network>,
    listener: TcpListener,
    tls: TlsAcceptor,
}

type Peer = TlsStream<TcpStream>;

impl Fixture {
    async fn new(offers_h2: bool, system: bool) -> Self {
        let CertifiedKey { cert, signing_key } =
            generate_simple_self_signed(vec!["127.0.0.1".to_owned()]).unwrap();
        let mut store = RootCertStore::empty();
        store.add(cert.der().clone()).unwrap();
        let config = ServerConfig::builder_with_provider(Arc::new(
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
        Self {
            net: Arc::new(Network::from_roots(true, store, offers_h2, system).unwrap()),
            listener: TcpListener::bind("127.0.0.1:0").await.unwrap(),
            tls: TlsAcceptor::from(Arc::new(config)),
        }
    }

    async fn start(&self) -> (UnixStream, JoinHandle<ipc::Result<()>>) {
        let (mut client, mut worker) = UnixStream::pair().unwrap();
        let net = self.net.clone();
        let task = tokio::spawn(async move {
            let (mut reader, mut writer) = worker.split();
            let budget = Arc::new(Semaphore::new(1024));
            dispatch(
                &mut reader,
                &mut writer,
                &net,
                &budget,
                health::Ticket::new(&health::QUEUED),
            )
            .await
        });
        let addr = self.listener.local_addr().unwrap();
        let q = json!({
            "v": 1, "op": "http", "method": "POST", "body_len": 2,
            "url": format!("https://{addr}/backend-api/codex/responses"),
            "scope": format!("turn-h1-v1:{}", "ab".repeat(32)),
            "headers": [["authorization","Bearer synthetic"],["version",ipc::VERSION]]
        });
        ipc::json(&mut client.split().1, b'Q', &q).await.unwrap();
        ipc::frame(&mut client.split().1, b'B', b"{}")
            .await
            .unwrap();
        (client, task)
    }

    async fn accept(&self) -> Peer {
        let (socket, _) = self.listener.accept().await.unwrap();
        self.tls.accept(socket).await.unwrap()
    }
}

async fn request(peer: &mut Peer) {
    let mut buf = Vec::new();
    while !buf.ends_with(b"\r\n\r\n") {
        assert!(buf.len() < 4096);
        buf.push(peer.read_u8().await.unwrap());
    }
    let head = String::from_utf8(buf).unwrap();
    assert!(head.starts_with("POST /backend-api/codex/responses HTTP/1.1\r\n"));
    assert!(!head.contains("turn-h1"));
    assert_eq!(peer.read_u16().await.unwrap(), u16::from_be_bytes(*b"{}"));
}

async fn receive(ipc: &mut UnixStream, tag: u8) -> Vec<u8> {
    assert_eq!(ipc.read_u8().await.unwrap(), tag);
    let size = ipc.read_u32().await.unwrap();
    assert!(size < 4096);
    let mut data = vec![0; size as usize];
    ipc.read_exact(&mut data).await.unwrap();
    data
}

async fn response(peer: &mut Peer, ipc: &mut UnixStream, status: u16, extra: &str) {
    let head = format!(
        "HTTP/1.1 {status} Test\r\n{extra}Content-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n{:x}\r\n",
        COMPLETE.len()
    );
    peer.write_all(head.as_bytes()).await.unwrap();
    peer.write_all(COMPLETE).await.unwrap();
    peer.write_all(b"\r\n").await.unwrap();
    let meta: Value = serde_json::from_slice(&receive(ipc, b'H').await).unwrap();
    assert_eq!(meta["status"], status);
    let mut data = Vec::new();
    while data.len() < COMPLETE.len() {
        data.extend(receive(ipc, b'D').await);
    }
    assert_eq!(data, COMPLETE);
}

async fn end(peer: &mut Peer, ipc: &mut UnixStream) {
    peer.write_all(b"0\r\n\r\n").await.unwrap();
    assert!(receive(ipc, b'F').await.is_empty());
    assert_eq!(ipc.read(&mut [0]).await.unwrap(), 0);
}

async fn closed(peer: &mut Peer) {
    assert!(matches!(peer.read(&mut [0]).await, Ok(0) | Err(_)));
}

#[tokio::test]
async fn turn_h1_confirmation_reuses_exclusively_and_uncertain_send_never_replays() {
    timeout(LIMIT, async {
        let fixture = Fixture::new(false, true).await;
        let (mut first, task) = fixture.start().await;
        let mut peer = fixture.accept().await;
        request(&mut peer).await;
        response(&mut peer, &mut first, 200, "").await;
        end(&mut peer, &mut first).await;
        // A fast receipt must not be consumed by the cancellation branch.
        first.write_all(ACK).await.unwrap();
        drop(first);
        task.await.unwrap().unwrap();

        let (_next, reused) = fixture.start().await;
        request(&mut peer).await;
        // Same scope, but the first socket has a pending response. No
        // pipelining, wait on another lease, or new request on that socket.
        let (parallel, concurrent) = fixture.start().await;
        let mut other = fixture.accept().await;
        request(&mut other).await;
        drop(parallel);
        assert_eq!(concurrent.await.unwrap().unwrap_err().code, "ipc");
        closed(&mut other).await;
        drop(peer);
        let err = reused.await.unwrap().unwrap_err();
        assert!(!err.unsent);
        assert_eq!(err.code, "http");
        assert!(
            timeout(Duration::from_millis(100), fixture.listener.accept())
                .await
                .is_err()
        );
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn turn_h1_missing_malformed_and_early_receipts_discard_the_socket() {
    timeout(LIMIT, async {
        let fixture = Fixture::new(false, true).await;
        for ack in [
            &[][..],
            b"F\0\0\0\0",
            b"K\0\0\0\x01x",
            b"K\0",
            b"K\0\0\0\0x",
        ] {
            let (mut client, task) = fixture.start().await;
            let mut peer = fixture.accept().await;
            request(&mut peer).await;
            response(&mut peer, &mut client, 200, "").await;
            end(&mut peer, &mut client).await;
            client.write_all(ack).await.unwrap();
            drop(client);
            task.await.unwrap().unwrap();
            closed(&mut peer).await;
        }
        for early_ack in [true, false] {
            let (mut client, task) = fixture.start().await;
            let mut peer = fixture.accept().await;
            request(&mut peer).await;
            response(&mut peer, &mut client, 200, "").await;
            // Even a complete SSE event cannot replace the HTTP body EOF.
            if early_ack {
                client.write_all(ACK).await.unwrap();
            } else {
                drop(client);
            }
            assert_eq!(task.await.unwrap().unwrap_err().code, "ipc");
            closed(&mut peer).await;
        }
        let (mut silent, task) = fixture.start().await;
        let mut peer = fixture.accept().await;
        request(&mut peer).await;
        response(&mut peer, &mut silent, 200, "").await;
        end(&mut peer, &mut silent).await;
        task.await.unwrap().unwrap();
        closed(&mut peer).await;
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn turn_h1_unauthorized_close_and_other_trust_modes_never_recycle() {
    timeout(LIMIT, async {
        for (offers_h2, system, status, extra) in [
            (false, true, 401, ""),
            (false, true, 200, "Connection: close\r\n"),
            (false, false, 200, ""), // SSL_CERT_DIR
            (true, false, 200, ""),  // explicit CA, H1 negotiated
        ] {
            let fixture = Fixture::new(offers_h2, system).await;
            let (mut client, task) = fixture.start().await;
            let mut peer = fixture.accept().await;
            request(&mut peer).await;
            response(&mut peer, &mut client, status, extra).await;
            end(&mut peer, &mut client).await;
            // The worker may have already closed the Unix side.
            let _ = client.write_all(ACK).await;
            task.await.unwrap().unwrap();
            closed(&mut peer).await;
        }
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn turn_h1_trailers_upgrade_and_codings_forward_without_recycling() {
    timeout(LIMIT, async {
        let fixture = Fixture::new(false, true).await;
        for (headers, trailer) in [
            ("Trailer: X-Check\r\n", ""),
            ("Trailer: X-Check\r\n", "X-Check: present\r\n"),
            ("", "X-Check: undeclared\r\n"),
            ("Upgrade: h2c\r\n", ""),
            ("Content-Encoding: identity\r\n", ""),
            ("Content-Encoding: gzip\r\n", ""),
            ("Transfer-Encoding: gzip\r\n", ""),
        ] {
            let (mut client, task) = fixture.start().await;
            let mut peer = fixture.accept().await;
            request(&mut peer).await;
            // The worker must relay even opaque encoded bytes verbatim.
            response(&mut peer, &mut client, 200, headers).await;
            let end = format!("0\r\n{trailer}\r\n");
            peer.write_all(end.as_bytes()).await.unwrap();
            assert!(receive(&mut client, b'F').await.is_empty());
            assert_eq!(client.read(&mut [0]).await.unwrap(), 0);
            // An otherwise valid K cannot override the wire restrictions.
            // The worker may already have closed its end of the socket.
            let _ = client.write_all(ACK).await;
            drop(client);
            task.await.unwrap().unwrap();
            closed(&mut peer).await;
        }
    })
    .await
    .unwrap();
}
