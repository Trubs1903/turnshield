//! Loopback-only HTTP/1.1 -> HTTPS/HTTP2 transport sidecar for TurnShield.
//!
//! TurnShield (Go) performs authentication, turn counting, folding, redaction,
//! retries and streaming accounting. It sends the already-final request to this
//! sidecar, which is solely responsible for opening the upstream TLS connection
//! with the Rust stack. The target URL is supplied in X-TS-Upstream-URL and is
//! removed before the provider sees the request.

use std::env;
use std::error::Error;
use std::net::SocketAddr;
use std::sync::Arc;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};

type BoxError = Box<dyn Error + Send + Sync>;

struct ParsedRequest {
    method: String,
    headers: Vec<(String, String)>,
    body: Vec<u8>,
}

async fn read_request(stream: &mut TcpStream) -> Result<Option<ParsedRequest>, BoxError> {
    let mut buf = Vec::with_capacity(16 * 1024);
    let header_end;
    loop {
        if let Some(pos) = find_headers_end(&buf) {
            header_end = pos;
            break;
        }
        if buf.len() > 128 * 1024 {
            return Err("request headers too large".into());
        }
        let mut chunk = [0u8; 8192];
        let n = stream.read(&mut chunk).await?;
        if n == 0 {
            return Ok(None);
        }
        buf.extend_from_slice(&chunk[..n]);
    }
    let head = std::str::from_utf8(&buf[..header_end])?;
    let mut lines = head.split("\r\n");
    let request_line = lines.next().ok_or("empty request")?;
    let mut parts = request_line.split_whitespace();
    let method = parts.next().ok_or("missing method")?.to_string();
    let _path = parts.next().ok_or("missing path")?;
    let mut headers = Vec::new();
    let mut content_length = 0usize;
    for line in lines {
        if line.is_empty() {
            continue;
        }
        let (name, value) = line.split_once(':').ok_or("bad header")?;
        let name = name.trim().to_string();
        let value = value.trim().to_string();
        if name.eq_ignore_ascii_case("content-length") {
            content_length = value.parse().unwrap_or(0);
        }
        headers.push((name, value));
    }
    let mut body = buf[header_end + 4..].to_vec();
    while body.len() < content_length {
        let mut chunk = vec![0u8; content_length - body.len()];
        let n = stream.read(&mut chunk).await?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(&chunk[..n]);
    }
    body.truncate(content_length);
    Ok(Some(ParsedRequest { method, headers, body }))
}

fn find_headers_end(buf: &[u8]) -> Option<usize> {
    buf.windows(4).position(|w| w == b"\r\n\r\n")
}

async fn write_response(
    stream: &mut TcpStream,
    status: u16,
    reason: &str,
    headers: &[(String, String)],
    upstream: &mut reqwest::Response,
) -> Result<(), BoxError> {
    let mut head = format!("HTTP/1.1 {status} {reason}\r\n");
    for (name, value) in headers {
        let lower = name.to_ascii_lowercase();
        if matches!(lower.as_str(), "content-length" | "transfer-encoding" | "connection") {
            continue;
        }
        head.push_str(name);
        head.push_str(": ");
        head.push_str(value);
        head.push_str("\r\n");
    }
    head.push_str("Transfer-Encoding: chunked\r\nConnection: close\r\n\r\n");
    stream.write_all(head.as_bytes()).await?;
    while let Some(chunk) = upstream.chunk().await? {
        if chunk.is_empty() {
            continue;
        }
        stream.write_all(format!("{:x}\r\n", chunk.len()).as_bytes()).await?;
        stream.write_all(&chunk).await?;
        stream.write_all(b"\r\n").await?;
        stream.flush().await?;
    }
    stream.write_all(b"0\r\n\r\n").await?;
    stream.flush().await?;
    Ok(())
}

async fn write_error(stream: &mut TcpStream, status: u16, message: &str) -> Result<(), BoxError> {
    let body = format!("{message}\n");
    let head = format!(
        "HTTP/1.1 {status} Error\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );
    stream.write_all(head.as_bytes()).await?;
    stream.write_all(body.as_bytes()).await?;
    stream.flush().await?;
    Ok(())
}

async fn handle(mut stream: TcpStream, client: Arc<reqwest::Client>) {
    let req = match read_request(&mut stream).await {
        Ok(Some(req)) => req,
        Ok(None) => return,
        Err(e) => {
            let _ = write_error(&mut stream, 400, &format!("bad request: {e}")).await;
            return;
        }
    };
    let mut target = None;
    let method = match reqwest::Method::from_bytes(req.method.as_bytes()) {
        Ok(m) => m,
        Err(_) => {
            let _ = write_error(&mut stream, 400, "bad method").await;
            return;
        }
    };
    let mut forwarded = Vec::new();
    for (name, value) in &req.headers {
        let lower = name.to_ascii_lowercase();
        if lower == "x-ts-upstream-url" {
            target = Some(value.clone());
            continue;
        }
        if matches!(
            lower.as_str(),
            "host" | "content-length" | "connection" | "transfer-encoding" | "accept-encoding"
        ) {
            continue;
        }
        forwarded.push((name.clone(), value.clone()));
    }
    let target = match target {
        Some(t) if !t.is_empty() => t,
        _ => {
            let _ = write_error(&mut stream, 400, "missing X-TS-Upstream-URL").await;
            return;
        }
    };
    let mut builder = client.request(method, &target).body(req.body);
    for (name, value) in forwarded {
        builder = builder.header(&name, &value);
    }
    let upstream = match builder.send().await {
        Ok(r) => r,
        Err(e) => {
            eprintln!("forward {} {} -> error: {e}", req.method, target);
            let _ = write_error(&mut stream, 502, &format!("upstream: {e}")).await;
            return;
        }
    };
    let status = upstream.status().as_u16();
    eprintln!("forward {} {} -> {}", req.method, target, status);
    let reason = upstream.status().canonical_reason().unwrap_or("OK");
    let headers: Vec<(String, String)> = upstream
        .headers()
        .iter()
        .filter_map(|(k, v)| v.to_str().ok().map(|v| (k.as_str().to_string(), v.to_string())))
        .collect();
    let mut upstream = upstream;
    if let Err(e) = write_response(&mut stream, status, reason, &headers, &mut upstream).await {
        eprintln!("write response error: {e}");
    }
}

#[tokio::main]
async fn main() -> Result<(), BoxError> {
    let listen = env::args()
        .skip_while(|a| a != "--listen")
        .nth(1)
        .or_else(|| env::var("TURNSHIELD_TRANSPORT_LISTEN").ok())
        .unwrap_or_else(|| "127.0.0.1:8790".to_string());
    let addr: SocketAddr = listen.parse()?;
    let client = Arc::new(
        reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .build()?,
    );
    let listener = TcpListener::bind(addr).await?;
    eprintln!("ts-transport listening on {addr}");
    loop {
        let (stream, _) = listener.accept().await?;
        let client = client.clone();
        tokio::spawn(async move {
            handle(stream, client).await;
        });
    }
}
