// Tungstenite keeps only the already-buffered tail of a non-101 response. Read
// the rest according to HTTP framing before reporting a complete rejection.
use std::io::Cursor;

use http::{HeaderMap, StatusCode, header};
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncReadExt, BufReader};

use crate::ipc::{Failure, Result};

const LIMIT: usize = 1 << 20;
const BODY: Failure = Failure::new("ws_rejection_incomplete");

pub async fn body(
    status: StatusCode,
    headers: &HeaderMap,
    prefix: Vec<u8>,
    stream: impl AsyncRead + Unpin,
) -> Result<Vec<u8>> {
    if status.is_informational()
        || status == StatusCode::NO_CONTENT
        || status == StatusCode::NOT_MODIFIED
    {
        return Ok(Vec::new());
    }
    let mut buffer = Vec::new();
    let mut input = BufReader::new(Cursor::new(prefix).chain(stream).take((2 * LIMIT) as u64));
    let encoding = headers.get(header::TRANSFER_ENCODING);
    let length = headers.get(header::CONTENT_LENGTH);
    if length.is_some() && encoding.is_some()
        || headers.get_all(header::TRANSFER_ENCODING).iter().count() > 1
        || headers.get_all(header::CONTENT_LENGTH).iter().count() > 1
    {
        return Err(BODY);
    }
    if let Some(encoding) = encoding {
        if !encoding.as_bytes().eq_ignore_ascii_case(b"chunked") {
            return Err(BODY);
        }
        let mut line = Vec::new();
        loop {
            line.clear();
            (&mut input)
                .take(8192)
                .read_until(b'\n', &mut line)
                .await
                .map_err(|_| BODY)?;
            let size = match httparse::parse_chunk_size(&line) {
                Ok(httparse::Status::Complete((bytes, n)))
                    if bytes == line.len() && n <= (LIMIT - buffer.len()) as u64 =>
                {
                    n as usize
                }
                _ => return Err(BODY),
            };
            if size == 0 {
                loop {
                    line.clear();
                    (&mut input)
                        .take(8192)
                        .read_until(b'\n', &mut line)
                        .await
                        .map_err(|_| BODY)?;
                    if !line.ends_with(b"\r\n") {
                        return Err(BODY);
                    }
                    if line == b"\r\n" {
                        return Ok(buffer);
                    }
                }
            }
            let start = buffer.len();
            buffer.resize(start + size, 0);
            input
                .read_exact(&mut buffer[start..])
                .await
                .map_err(|_| BODY)?;
            if input.read_u16().await.map_err(|_| BODY)? != 0x0d0a {
                return Err(BODY);
            }
        }
    }
    if let Some(n) = length {
        let len: usize = n.to_str().map_err(|_| BODY)?.parse().map_err(|_| BODY)?;
        if len > LIMIT {
            return Err(BODY);
        }
        buffer.resize(len, 0);
        input.read_exact(&mut buffer).await.map_err(|_| BODY)?;
    } else {
        input
            .take((LIMIT + 1) as u64)
            .read_to_end(&mut buffer)
            .await
            .map_err(|_| BODY)?;
        if buffer.len() > LIMIT {
            return Err(BODY);
        }
    }
    Ok(buffer)
}
