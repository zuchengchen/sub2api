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

pub async fn relay(
    writer: &mut WriteHalf<'_>,
    mut conn: Connection,
    req: Request,
    body: Vec<u8>,
    reservation: tokio::sync::OwnedSemaphorePermit,
    deadline: Instant,
) -> Result<()> {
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
    // Encoded bodies are left intact. A premature EOF or invalid transfer
    // coding must never be signalled as successful completion to Go.
    while let Some(frame) = response.body_mut().frame().await {
        if let Ok(data) = frame.map_err(|_| Failure::new("http_body"))?.into_data() {
            for chunk in data.chunks(64 << 10) {
                ipc::frame(writer, b'D', chunk).await?;
            }
        }
    }
    ipc::frame(writer, b'F', &[]).await
}
