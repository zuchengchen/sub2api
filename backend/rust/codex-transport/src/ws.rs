use std::{sync::Arc, time::Duration};

use futures_util::{Sink, SinkExt, StreamExt};
use tokio::{
    io::AsyncReadExt,
    net::unix::{ReadHalf, WriteHalf},
    sync::{Semaphore, mpsc},
    time::{Instant, timeout, timeout_at},
};
use tungstenite::{
    Error, Message,
    client::IntoClientRequest,
    extensions::compression::deflate::DeflateConfig,
    protocol::{
        CloseFrame, WebSocketConfig,
        frame::{
            Fragment, Frame,
            coding::{CloseCode, Data},
        },
    },
};

use crate::{
    ipc::{self, Failure, MAX_REQUEST, MAX_RESPONSE_WS, Result},
    network::{Request, Secure},
    reject,
};

const WS: Failure = Failure::new("websocket");
const WRITE: Duration = Duration::from_secs(30);

pub async fn relay(
    reader: &mut ReadHalf<'_>,
    writer: &mut WriteHalf<'_>,
    stream: &mut Secure,
    req: Request,
    compress: bool,
    budget: &Arc<Semaphore>,
    deadline: Instant,
) -> Result<()> {
    let mut config = WebSocketConfig::default()
        .max_message_size(Some(MAX_RESPONSE_WS))
        .max_frame_size(Some(MAX_RESPONSE_WS))
        .max_write_buffer_size(MAX_REQUEST + (1 << 20));
    if compress {
        config.extensions.permessage_deflate = Some(DeflateConfig::default());
    }
    let mut request = req
        .uri
        .into_client_request()
        .map_err(|_| Failure::INVALID)?;
    // Tungstenite extracts the five mandatory handshake fields using
    // HeaderMap::remove, which swaps in the last field. Keep the generated
    // fields together at the end so this preserves the application order.
    let generated = std::mem::take(request.headers_mut());
    for (name, value) in req.headers {
        request.headers_mut().append(name, value);
    }
    request.headers_mut().extend(generated);
    let handshake = tokio::select! {
        biased;
        _ = reader.read_u8() => return Err(Failure::IPC),
        r = timeout_at(deadline, tokio_tungstenite::client_async_with_config(
            request,&mut *stream,Some(config)
        )) => r.map_err(|_| Failure::TIMEOUT)?,
    };
    let (ws, response) = match handshake {
        Ok(pair) => pair,
        Err(Error::Http(response)) => {
            let (parts, prefix) = response.into_parts();
            ipc::head(writer, parts.status, &parts.headers, Some(parts.version)).await?;
            let data = tokio::select! {
                _ = reader.read_u8() => return Err(Failure::IPC),
                r = timeout_at(deadline, reject::body(parts.status,&parts.headers,prefix.unwrap_or_default(),stream)) =>
                    r.map_err(|_| Failure::TIMEOUT)??,
            };
            for chunk in data.chunks(64 << 10) {
                ipc::frame(writer, b'D', chunk).await?;
            }
            return ipc::frame(writer, b'F', &[]).await;
        }
        Err(_) => return Err(WS),
    };
    ipc::head(
        writer,
        response.status(),
        response.headers(),
        Some(response.version()),
    )
    .await?;
    let (mut tx, mut rx) = ws.split();
    let (outgoing, mut pending) = mpsc::channel(1);
    // One reader per direction. Never cancel and restart a partial IPC read
    // when an upstream event wins the race. EOF also interrupts blocked sends.
    let receive = async {
        loop {
            let item = ipc::data(reader, None, budget).await?;
            outgoing.send(item).await.map_err(|_| Failure::IPC)?;
        }
    };
    let forward = async {
        loop {
            let event = {
                let send = async {
                    let (kind, data, _permit) = pending.recv().await.ok_or(Failure::IPC)?;
                    let message = outbound(kind, data)?;
                    let notified = matches!(kind, b'T' | b'B');
                    timeout(WRITE, send_message(&mut tx, message))
                        .await
                        .map_err(|_| Failure::TIMEOUT)?
                        .map_err(|_| WS)?;
                    Ok::<_, Failure>(notified)
                };
                tokio::pin!(send);
                loop {
                    tokio::select! {
                        biased;
                        sent = &mut send => {
                            // SinkExt::send includes poll_flush. No acceptance
                            // receipt is emitted for a failed or pending send.
                            if sent? { ipc::frame(writer,b'W',&[]).await?; }
                            break None;
                        }
                        msg = rx.next() => {
                            let msg = msg.ok_or(WS)?.map_err(|_| WS)?;
                            match msg {
                                Message::Text(data) => ipc::frame(writer,b'T',data.as_bytes()).await?,
                                Message::Binary(data) => ipc::frame(writer,b'B',&data).await?,
                                Message::Pong(data) => ipc::frame(writer,b'A',&data).await?,
                                // Tungstenite queues a pong and drives its flush on the next poll.
                                Message::Ping(data) => ipc::frame(writer,b'P',&data).await?,
                                Message::Close(close) => break Some(close),
                                Message::Frame(_) => return Err(WS),
                            }
                        }
                    }
                }
            };
            if let Some(close) = event {
                // Flush the protocol's automatic close reply before dropping the socket.
                flush(&mut tx).await;
                let mut bytes = Vec::with_capacity(125);
                if let Some(close) = close {
                    bytes.extend_from_slice(&u16::from(close.code).to_be_bytes());
                    bytes.extend_from_slice(close.reason.as_bytes());
                }
                return ipc::frame(writer, b'C', &bytes).await;
            }
        }
    };
    tokio::select! {
        r = receive => r,
        r = forward => r,
    }
}

// Match the 0.180.0 WS upload boundary. Split bytes, not Unicode scalar
// values: UTF-8 validity is checked once, at the message level. Tungstenite
// applies negotiated extensions to the message across fragments.
async fn send_message<S: Sink<Message> + Unpin>(
    tx: &mut S,
    message: Message,
) -> std::result::Result<(), S::Error> {
    const CHUNK: usize = 1 << 20;
    let data = match message {
        Message::Text(text) if text.len() > CHUNK => bytes::Bytes::from(text),
        single => return tx.send(single).await,
    };
    for offset in (0..data.len()).step_by(CHUNK) {
        let end = (offset + CHUNK).min(data.len());
        let op = if offset == 0 {
            Data::Text
        } else {
            Data::Continue
        };
        let fin = if end == data.len() {
            Fragment::Final
        } else {
            Fragment::More
        };
        tx.feed(Message::Frame(Frame::message_fragment(
            data.slice(offset..end),
            op,
            fin,
        )))
        .await?;
    }
    tx.flush().await
}

async fn flush(tx: &mut (impl Sink<Message> + Unpin)) {
    let _ = timeout(Duration::from_secs(2), tx.flush()).await;
}

fn outbound(tag: u8, payload: Vec<u8>) -> Result<Message> {
    Ok(match tag {
        b'T' => Message::Text(
            String::from_utf8(payload)
                .map_err(|_| Failure::INVALID)?
                .into(),
        ),
        b'B' => Message::Binary(payload.into()),
        b'P' => Message::Ping(payload.into()),
        b'A' => Message::Pong(payload.into()),
        b'C' if payload.is_empty() => Message::Close(None),
        b'C' if payload.len() >= 2 => {
            let code = CloseCode::from(u16::from_be_bytes([payload[0], payload[1]]));
            if !code.is_allowed() {
                return Err(Failure::INVALID);
            }
            let reason = std::str::from_utf8(&payload[2..])
                .map_err(|_| Failure::INVALID)?
                .into();
            Message::Close(Some(CloseFrame { code, reason }))
        }
        _ => return Err(Failure::INVALID),
    })
}
