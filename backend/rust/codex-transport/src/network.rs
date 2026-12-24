// Explicit routes only. The transport never consults ambient proxy variables,
// follows a redirect, or retries a failed send on another network path.
use std::{
    env, io,
    net::{IpAddr, SocketAddr},
    sync::Arc,
};

use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderName, HeaderValue, Method, Uri};
use percent_encoding::percent_decode_str;
use rustls::{
    ClientConfig, RootCertStore,
    client::Resumption,
    pki_types::{CertificateDer, ServerName, pem::PemObject},
};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt},
    net::{TcpStream, lookup_host},
};
use tokio_rustls::{TlsConnector, client::TlsStream};
use url::Url;

use crate::ipc::{Failure, Op, Query, Result, VERSION};

const POLICY: Failure = Failure::new("policy");
const PROXY: Failure = Failure::new("proxy");
const TLS: Failure = Failure::new("tls");

pub trait Stream: AsyncRead + AsyncWrite + Send + Unpin {}
impl<T: AsyncRead + AsyncWrite + Send + Unpin> Stream for T {}
type Socket = Box<dyn Stream>;
pub type Secure = TlsStream<Socket>;

pub struct Network {
    loopback: bool,
    pub pool: crate::pool::Pool,
    offers_h2: bool,
    system_roots: bool,
    plain_alpn: ClientConfig,
    http_alpn: ClientConfig,
}

pub struct Request {
    pub uri: Uri,
    pub method: Method,
    pub headers: Vec<(HeaderName, HeaderValue)>,
}

impl Request {
    pub fn validate(query: &Query, loopback: bool) -> Result<Self> {
        let uri: Uri = query.url.parse().map_err(|_| POLICY)?;
        let authority = uri.authority().ok_or(POLICY)?;
        let ws = query.op == Op::Ws;
        let host = uri.host().ok_or(POLICY)?;
        let path = uri.path();
        let method: Method = query.method.parse().map_err(|_| POLICY)?;
        if uri.scheme_str() != Some(if ws { "wss" } else { "https" })
            || query.url.contains(['#', '\\'])
            || authority.as_str().contains('@')
            || path.contains('%')
            || path.contains("//")
            || path.split('/').any(|s| matches!(s, "." | ".."))
            || !matches!(
                method,
                Method::GET | Method::POST | Method::DELETE | Method::PATCH | Method::PUT
            )
            || ws && method != Method::GET
        {
            return Err(POLICY);
        }
        // Test services can serve arbitrary fixture paths only on loopback.
        // Production authorities are exact and the only allowed port is 443.
        if loopback {
            if !local_name(host) || authority.as_str() != host && uri.port_u16().is_none() {
                return Err(POLICY);
            }
        } else {
            if authority.as_str() != host && authority.as_str() != format!("{host}:443") {
                return Err(POLICY);
            }
            let permitted = match host {
                "chatgpt.com" => {
                    path.starts_with("/backend-api/codex/")
                        || (!ws && path.starts_with("/backend-api/wham/"))
                }
                "api.openai.com" => {
                    !ws && method == Method::POST
                        && uri.query().is_none()
                        && path == "/v1/responses/input_tokens"
                        || ws
                            && uri.query().is_none()
                            && path.strip_prefix("/v1/live/").is_some_and(|id| {
                                !id.is_empty()
                                    && id
                                        .bytes()
                                        .all(|c| c.is_ascii_alphanumeric() || b"-_.".contains(&c))
                            })
                }
                "auth.openai.com" => !ws && method == Method::POST && path == "/oauth/token",
                _ => false,
            };
            if !permitted {
                return Err(POLICY);
            }
        }
        let mut headers: Vec<(HeaderName, HeaderValue)> = Vec::new();
        for (name, value) in query.headers.iter().flatten() {
            let name = HeaderName::from_bytes(name.as_bytes()).map_err(|_| POLICY)?;
            match name.as_str() {
                // Transport-generated fields cannot be overridden by an IPC peer.
                "host" if value.eq_ignore_ascii_case(authority.as_str()) => continue,
                "content-length" if !ws && value == &query.body_len.to_string() => continue,
                "host"
                | "content-length"
                | "connection"
                | "proxy-connection"
                | "proxy-authorization"
                | "proxy-authenticate"
                | "upgrade"
                | "transfer-encoding"
                | "te"
                | "trailer"
                | "keep-alive"
                | "expect"
                | "http2-settings"
                | "sec-websocket-key"
                | "sec-websocket-accept"
                | "sec-websocket-extensions"
                | "sec-websocket-version" => return Err(POLICY),
                "version" if value != VERSION => return Err(POLICY),
                _ => {}
            }
            if matches!(
                name.as_str(),
                "authorization" | "chatgpt-account-id" | "version"
            ) && headers.iter().any(|(previous, _)| previous == name)
            {
                return Err(POLICY);
            }
            let mut value = HeaderValue::from_str(value).map_err(|_| POLICY)?;
            if matches!(
                name.as_str(),
                "authorization"
                    | "cookie"
                    | "chatgpt-account-id"
                    | "session-id"
                    | "thread-id"
                    | "x-api-key"
                    | "x-codex-installation-id"
            ) {
                value.set_sensitive(true);
            }
            headers.push((name, value));
        }
        Ok(Self {
            uri,
            method,
            headers,
        })
    }
}

fn local_name(host: &str) -> bool {
    host == "localhost"
        || unbracket(host)
            .parse::<IpAddr>()
            .is_ok_and(|ip| ip.is_loopback())
}
fn unbracket(host: &str) -> &str {
    host.strip_prefix('[')
        .and_then(|s| s.strip_suffix(']'))
        .unwrap_or(host)
}

fn public_endpoint(ip: IpAddr) -> bool {
    match ip.to_canonical() {
        IpAddr::V4(v) => {
            !v.is_private()
                && !v.is_loopback()
                && !v.is_documentation()
                && !v.is_link_local()
                && !v.is_multicast()
                && v.octets()[0] != 0
                && v.octets()[0] < 240
                && !matches!(
                    v.octets(),
                    [100, 64..=127, _, _] | [198, 18..=19, _, _] | [192, 0, 0, _]
                )
        }
        IpAddr::V6(v) => {
            v.segments()[0] & 0xe000 == 0x2000
                && !matches!(v.segments(), [0x2001, 0xdb8, ..] | [0x3fff, 0..=0xfff, ..])
        }
    }
}

impl Network {
    pub fn load(loopback: bool) -> io::Result<Self> {
        let mut roots = RootCertStore::empty();
        roots.add_parsable_certificates(rustls_native_certs::load_native_certs().certs);
        let custom = ["CODEX_CA_CERTIFICATE", "SSL_CERT_FILE"]
            .into_iter()
            .filter_map(env::var_os)
            .find(|v| !v.is_empty());
        if let Some(path) = custom.as_ref() {
            let mut loaded = false;
            for cert in
                CertificateDer::pem_file_iter(path).map_err(|_| io::ErrorKind::InvalidData)?
            {
                roots
                    .add(cert.map_err(|_| io::ErrorKind::InvalidData)?)
                    .map_err(|_| io::ErrorKind::InvalidData)?;
                loaded = true;
            }
            if !loaded {
                return Err(io::ErrorKind::InvalidData.into());
            }
        }
        // rustls-native-certs also honors SSL_CERT_DIR, independently of
        // the explicit CA that opts HTTP into ALPN. Keep those routes single-use.
        let system_roots = custom.is_none()
            && env::var_os("SSL_CERT_FILE").is_none()
            && env::var_os("SSL_CERT_DIR").is_none();
        Self::from_roots(loopback, roots, custom.is_some(), system_roots)
    }

    fn from_roots(
        loopback: bool,
        roots: RootCertStore,
        offers_h2: bool,
        system_roots: bool,
    ) -> io::Result<Self> {
        if roots.is_empty() {
            return Err(io::ErrorKind::InvalidData.into());
        }
        let mut config = ClientConfig::builder_with_provider(Arc::new(
            rustls::crypto::aws_lc_rs::default_provider(),
        ))
        .with_safe_default_protocol_versions()
        .map_err(|_| io::ErrorKind::InvalidData)?
        .with_root_certificates(roots)
        .with_no_client_auth();
        // Avoid carrying tickets across account or proxy boundaries.
        config.resumption = Resumption::disabled();
        let plain_alpn = config.clone();
        if offers_h2 {
            config.alpn_protocols = vec![b"h2".to_vec(), b"http/1.1".to_vec()];
        }
        Ok(Self {
            loopback,
            pool: Default::default(),
            offers_h2,
            system_roots,
            plain_alpn,
            http_alpn: config,
        })
    }

    pub fn offers_h2(&self) -> bool {
        self.offers_h2
    }

    pub fn allows_turn_h1(&self) -> bool {
        self.system_roots && !self.offers_h2
    }

    pub fn validate(&self, q: &Query) -> Result<Request> {
        Request::validate(q, self.loopback)
    }

    async fn tcp(&self, hostname: &str, port: u16, proxy: bool) -> Result<TcpStream> {
        // Pin the DNS result used in the check. No second name lookup.
        let addresses: Vec<SocketAddr> = lookup_host((hostname, port))
            .await
            .map_err(|_| Failure::CONNECT)?
            .take(16)
            .collect();
        if addresses.iter().any(|a| {
            if self.loopback {
                !a.ip().is_loopback()
            } else {
                // Proxies can be local, but only the gateway supplies proxy URLs.
                !proxy && !public_endpoint(a.ip())
            }
        }) {
            return Err(POLICY);
        }
        let stream = TcpStream::connect(&addresses[..])
            .await
            .map_err(|_| Failure::CONNECT)?;
        stream.set_nodelay(true).map_err(|_| Failure::CONNECT)?;
        Ok(stream)
    }

    pub async fn connect(&self, req: &Request, q: &Query) -> Result<Secure> {
        let host = req.uri.host().ok_or(POLICY)?;
        let port = req.uri.port_u16().unwrap_or(443);
        let stream: Socket = if q.proxy.is_empty() {
            Box::new(self.tcp(unbracket(host), port, false).await?)
        } else {
            self.proxy(&q.proxy, host, port, q.op == Op::Ws).await?
        };
        let connector = if q.op == Op::Ws {
            &self.plain_alpn
        } else {
            &self.http_alpn
        };
        // Give each new connection a private session store. This preserves
        // the release client defaults without sharing TLS state between
        // credential owners, proxy endpoints or reconnects.
        let mut attempt = connector.clone();
        attempt.resumption = Resumption::in_memory_sessions(1);
        TlsConnector::from(Arc::new(attempt))
            .connect(server_name(host)?, stream)
            .await
            .map_err(|_| TLS)
    }

    async fn proxy(&self, text: &str, host: &str, port: u16, websocket: bool) -> Result<Socket> {
        if text.len() > 4096 || text.contains(['\\', '\n', '\t', '\r']) || !text.contains("://") {
            return Err(POLICY);
        }
        let uri = Url::parse(text).map_err(|_| POLICY)?;
        let proxy_host = uri.host_str().ok_or(POLICY)?;
        if self.loopback && !local_name(proxy_host)
            || !matches!(uri.path(), "" | "/")
            || uri.query().is_some()
            || uri.fragment().is_some()
        {
            return Err(POLICY);
        }
        let default = match uri.scheme() {
            "http" => 80,
            "https" => 443,
            "socks5" | "socks5h" => 1080,
            _ => return Err(POLICY),
        };
        let raw = self
            .tcp(unbracket(proxy_host), uri.port().unwrap_or(default), true)
            .await?;
        let mut stream: Socket = if uri.scheme() == "https" {
            Box::new(
                TlsConnector::from(Arc::new(self.plain_alpn.clone()))
                    .connect(server_name(proxy_host)?, Box::new(raw) as Socket)
                    .await
                    .map_err(|_| TLS)?,
            )
        } else {
            Box::new(raw)
        };
        let user: Vec<u8> = percent_decode_str(uri.username()).collect();
        let pass: Vec<u8> = percent_decode_str(uri.password().unwrap_or_default()).collect();
        if default == 1080 {
            socks(&mut stream, unbracket(host), port, &user, &pass)
                .await
                .map_err(|_| PROXY)?;
        } else {
            tunnel(&mut stream, host, port, &user, &pass, websocket)
                .await
                .map_err(|_| PROXY)?;
        }
        Ok(stream)
    }
}

fn server_name(host: &str) -> Result<ServerName<'static>> {
    ServerName::try_from(unbracket(host).to_owned()).map_err(|_| POLICY)
}

async fn tunnel(
    stream: &mut Socket,
    host: &str,
    port: u16,
    user: &[u8],
    pass: &[u8],
    websocket: bool,
) -> io::Result<()> {
    let mut request = format!("CONNECT {host}:{port} HTTP/1.1\r\nHost: {host}:{port}\r\n");
    if websocket {
        request.push_str("Proxy-Connection: Keep-Alive\r\n");
    }
    if !user.is_empty() || !pass.is_empty() {
        if user.contains(&b':') {
            return Err(io::ErrorKind::InvalidInput.into());
        }
        request.push_str("Proxy-Authorization: Basic ");
        request.push_str(&STANDARD.encode([user, b":", pass].concat()));
        request.push_str("\r\n");
    }
    request.push_str("\r\n");
    stream.write_all(request.as_bytes()).await?;
    stream.flush().await?;
    let mut buf = [0u8; 16384];
    let mut end = 0;
    while end < buf.len() {
        let len = stream.read(&mut buf[end..]).await?;
        if len == 0 {
            break;
        }
        end += len;
        let mut headers = [httparse::EMPTY_HEADER; 64];
        let mut response = httparse::Response::new(&mut headers);
        match response.parse(&buf[..end]) {
            Ok(httparse::Status::Complete(n)) if n == end && response.code == Some(200) => {
                return Ok(());
            }
            Ok(httparse::Status::Partial) => {}
            _ => break,
        }
    }
    Err(io::ErrorKind::InvalidData.into())
}

async fn socks(
    stream: &mut Socket,
    host: &str,
    port: u16,
    user: &[u8],
    pass: &[u8],
) -> io::Result<()> {
    let auth = !user.is_empty() || !pass.is_empty();
    if user.len() > 255 || pass.len() > 255 || host.len() > 255 {
        return Err(io::ErrorKind::InvalidInput.into());
    }
    let method = if auth { 2 } else { 0 };
    stream.write_all(&[5, 1, method]).await?;
    let mut reply = [0; 2];
    stream.read_exact(&mut reply).await?;
    if reply != [5, method] {
        return Err(io::ErrorKind::PermissionDenied.into());
    }
    if auth {
        stream.write_all(&[1, user.len() as u8]).await?;
        stream.write_all(user).await?;
        stream.write_all(&[pass.len() as u8]).await?;
        stream.write_all(pass).await?;
        stream.read_exact(&mut reply).await?;
        if reply != [1, 0] {
            return Err(io::ErrorKind::PermissionDenied.into());
        }
    }
    // Match the gateway's SOCKS proxy DNS policy for socks5 and socks5h.
    stream.write_all(&[5, 1, 0]).await?;
    match host.parse::<IpAddr>() {
        Ok(IpAddr::V4(addr)) => {
            stream.write_u8(1).await?;
            stream.write_all(&addr.octets()).await?;
        }
        Ok(IpAddr::V6(addr)) => {
            stream.write_u8(4).await?;
            stream.write_all(&addr.octets()).await?;
        }
        _ => {
            stream.write_all(&[3, host.len() as u8]).await?;
            stream.write_all(host.as_bytes()).await?;
        }
    }
    stream.write_u16(port).await?;
    let mut status = [0; 4];
    stream.read_exact(&mut status).await?;
    let size = match status {
        [5, 0, 0, 1] => 4,
        [5, 0, 0, 4] => 16,
        [5, 0, 0, 3] => usize::from(stream.read_u8().await?),
        _ => return Err(io::ErrorKind::InvalidData.into()),
    };
    stream.read_exact(&mut [0; 257][..size + 2]).await?;
    Ok(())
}

#[cfg(test)]
#[path = "turn_tests.rs"]
mod turn_tests;

#[cfg(test)]
mod tests {
    use super::*;

    fn query(url: &str, op: &str, method: &str) -> Query {
        serde_json::from_value(serde_json::json!({
            "url": url, "v": 1, "op": op, "method": method,
        }))
        .unwrap()
    }

    #[test]
    fn live_sideband_is_a_single_call_only() {
        assert!(
            Request::validate(
                &query("wss://api.openai.com/v1/live/rtc_a-19", "ws", "GET"),
                false
            )
            .is_ok()
        );
        for url in [
            "wss://api.openai.com/v1/live/",
            "wss://api.openai.com/v1/live/..",
            "wss://api.openai.com/v1/live/a/b",
            "wss://api.openai.com/v1/live/a%2fb",
            "wss://api.openai.com/v1/live/a?other=1",
            "wss://api.openai.com/v1/responses",
            "wss://api.openai.com:444/v1/live/a",
            "wss://api.openai.com.invalid/v1/live/a",
        ] {
            assert!(Request::validate(&query(url, "ws", "GET"), false).is_err());
        }
        assert!(
            Request::validate(
                &query("https://api.openai.com/v1/live/a", "http", "GET"),
                false
            )
            .is_err()
        );
    }

    #[test]
    fn live_sideband_cannot_override_the_worker_version() {
        for url in [
            "wss://api.openai.com/v1/live/rtc_a-19",
            "wss://chatgpt.com/backend-api/codex/live/rtc_a-19",
        ] {
            for version in ["0.166.0", "0.177.3", VERSION] {
                let mut q = query(url, "ws", "GET");
                q.headers = Some(vec![
                    ("version".into(), version.into()),
                    ("user-agent".into(), format!("codex_exec/{version}")),
                    ("originator".into(), "codex_exec".into()),
                    ("authorization".into(), "Bearer synthetic".into()),
                    ("x-oai-attestation".into(), "synthetic".into()),
                    ("session-id".into(), "synthetic".into()),
                    ("x-session-id".into(), "synthetic".into()),
                ]);
                assert_eq!(Request::validate(&q, false).is_ok(), version == VERSION);
            }
        }
    }

    #[test]
    fn approved_production_routes_do_not_expand_to_open_relay() {
        for (url, op, method) in [
            (
                "https://chatgpt.com/backend-api/codex/responses",
                "http",
                "POST",
            ),
            (
                "https://chatgpt.com:443/backend-api/wham/usage",
                "http",
                "GET",
            ),
            ("https://auth.openai.com/oauth/token", "http", "POST"),
            (
                "https://api.openai.com/v1/responses/input_tokens",
                "http",
                "POST",
            ),
            ("wss://chatgpt.com/backend-api/codex/responses", "ws", "GET"),
        ] {
            let q = query(url, op, method);
            assert!(Request::validate(&q, false).is_ok());
            assert!(Request::validate(&q, true).is_err());
        }
        for url in [
            "https://chatgpt.com.example/backend-api/codex/responses",
            "https://chatgpt.com@other.example/backend-api/codex/responses",
            "https://chatgpt.com/backend-api/codex/../other",
            "https://chatgpt.com/backend-api/codex/%2e%2e/other",
            "https://chatgpt.com:444/backend-api/codex/responses",
            "https://chatgpt.com/backend-api/codexish/responses",
            "http://chatgpt.com/backend-api/codex/responses",
            "https://auth.openai.com/oauth/other",
            "https://api.openai.com/v1/responses",
            "https://api.openai.com/v1/responses/input_tokens/extra",
            "https://api.openai.com/v1/responses/input_tokens?url=invalid",
            "https://127.0.0.1/backend-api/codex/responses",
        ] {
            assert!(Request::validate(&query(url, "http", "POST"), false).is_err());
        }
        assert!(!public_endpoint("::ffff:127.0.0.1".parse().unwrap()));
        assert!(!public_endpoint("169.254.169.254".parse().unwrap()));
        assert!(!public_endpoint("fd00::1".parse().unwrap()));
    }
}
