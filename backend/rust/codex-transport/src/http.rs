use bytes::Bytes;
use http::{HeaderValue, Method, StatusCode, header};
use http_body_util::{BodyExt, Full};
use tokio::{
    net::unix::WriteHalf,
    time::{Instant, timeout_at},
};

use crate::{
    ipc::{self, Failure, Result},
    network::Request,
    pool::Connection,
};

// Early response headers can arrive while the upload is still in progress.
// Account for the memory until hyper drops the last slice of the body.
struct Upload {
    data: Vec<u8>,
    _permit: tokio::sync::OwnedSemaphorePermit,
}
impl AsRef<[u8]> for Upload {
    fn as_ref(&self) -> &[u8] {
        &self.data
    }
}

// Only reuse a response with unambiguous HTTP/1.1 framing. Hyper validates
// the length and decodes chunk boundaries, but may pass through other
// transfer codings. Keep the original headers and body intact for Go.
fn clean_turn_headers(headers: &http::HeaderMap) -> bool {
    if headers.contains_key(header::TRAILER)
        || headers.contains_key(header::UPGRADE)
        || headers.contains_key(header::CONTENT_ENCODING)
    {
        return false;
    }
    let mut connection = headers.get_all(header::CONNECTION).iter();
    if connection
        .next()
        .is_some_and(|v| !v.as_bytes().eq_ignore_ascii_case(b"keep-alive"))
        || connection.next().is_some()
    {
        return false;
    }
    let mut lengths = headers.get_all(header::CONTENT_LENGTH).iter();
    let mut codings = headers.get_all(header::TRANSFER_ENCODING).iter();
    match (lengths.next(), codings.next()) {
        (Some(v), None) => {
            lengths.next().is_none() && !v.is_empty() && v.as_bytes().iter().all(u8::is_ascii_digit)
        }
        (None, Some(v)) => {
            codings.next().is_none() && v.as_bytes().eq_ignore_ascii_case(b"chunked")
        }
        _ => false,
    }
}

pub async fn relay(
    writer: &mut WriteHalf<'_>,
    mut conn: Connection,
    req: Request,
    body: Vec<u8>,
    reservation: tokio::sync::OwnedSemaphorePermit,
    deadline: Instant,
) -> Result<Option<Connection>> {
    let h2 = conn.is_h2();
    let mut builder = http::Request::builder().method(&req.method);
    // hyper's conn API never follows redirects or retries a request. HTTP/1
    // requires origin-form, while HTTP/2 needs a URI to generate :authority.
    builder = if h2 {
        builder.uri(&req.uri)
    } else {
        builder.uri(req.uri.path_and_query().ok_or(Failure::INVALID)?.as_str())
    };
    for (name, value) in req.headers {
        builder = builder.header(name, value);
    }
    if !h2 {
        builder = builder.header(
            header::HOST,
            req.uri.authority().ok_or(Failure::INVALID)?.as_str(),
        );
    }
    if !body.is_empty() || !matches!(req.method, Method::GET | Method::DELETE) {
        builder = builder.header(header::CONTENT_LENGTH, HeaderValue::from(body.len()));
    }
    let request = builder
        .body(Full::new(Bytes::from_owner(Upload {
            data: body,
            _permit: reservation,
        })))
        .map_err(|_| Failure::INVALID)?;
    // Keep the connection alive until the IPC stream completes. Once send is
    // attempted no failure is eligible for a transparent retry, including a
    // raced H2 close, stream reset or GOAWAY.
    let mut response = timeout_at(deadline, conn.send(request))
        .await
        .map_err(|_| Failure::TIMEOUT)?
        .map_err(|_| Failure::new("http"))?;
    if response.status() == StatusCode::SWITCHING_PROTOCOLS {
        return Err(Failure::PROTOCOL);
    }
    ipc::head(
        writer,
        response.status(),
        response.headers(),
        Some(response.version()),
    )
    .await?;
    // Go decodes the actual response and owns the response.completed
    // and application-level success decision. Do not buffer or reparse it.
    let mut candidate = conn.is_turn()
        && response.version() == http::Version::HTTP_11
        && response.status() == StatusCode::OK
        && clean_turn_headers(response.headers());
    let mut delivered = false;
    // Encoded bodies are left intact. A premature EOF or invalid transfer
    // coding must never be signalled as successful completion to Go.
    while let Some(frame) = response.body_mut().frame().await {
        let Ok(data) = frame.map_err(|_| Failure::new("http_body"))?.into_data() else {
            // Trailers can arrive without a Trailer declaration. IPC has
            // no trailer frame, so even a valid K cannot cover these bytes.
            candidate = false;
            continue;
        };
        for chunk in data.chunks(64 << 10) {
            ipc::frame(writer, b'D', chunk).await?;
            delivered = true;
        }
    }
    // No await after F. Leave the cancellation select before reading K.
    ipc::frame(writer, b'F', &[]).await?;
    Ok((candidate && delivered).then_some(conn))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn turn_h1_requires_one_unambiguous_message_length() {
        let mut headers = http::HeaderMap::new();
        assert!(!clean_turn_headers(&headers));
        headers.insert(header::CONTENT_LENGTH, HeaderValue::from(42));
        headers.insert(header::CONNECTION, HeaderValue::from_static("Keep-Alive"));
        assert!(clean_turn_headers(&headers));
        headers.insert(
            header::TRANSFER_ENCODING,
            HeaderValue::from_static("Chunked"),
        );
        assert!(!clean_turn_headers(&headers));
        headers.remove(header::CONTENT_LENGTH);
        assert!(clean_turn_headers(&headers));
        headers.append(header::CONNECTION, HeaderValue::from_static("Keep-Alive"));
        assert!(!clean_turn_headers(&headers));
        headers.remove(header::CONNECTION);
        headers.insert(
            header::TRANSFER_ENCODING,
            HeaderValue::from_static("gzip, chunked"),
        );
        assert!(!clean_turn_headers(&headers));
        headers.remove(header::TRANSFER_ENCODING);
        headers.append(header::CONTENT_LENGTH, HeaderValue::from(42));
        headers.append(header::CONTENT_LENGTH, HeaderValue::from(42));
        assert!(!clean_turn_headers(&headers));
    }
}
