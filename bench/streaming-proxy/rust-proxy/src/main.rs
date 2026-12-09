//! Axum/Tokio SSE streaming proxy: the Rust side of the Go-vs-Rust benchmark.
//! Behavior must stay identical to go-proxy.
use axum::{
    body::{Body, Bytes},
    extract::{DefaultBodyLimit, State},
    http::{header, HeaderMap, StatusCode},
    response::{IntoResponse, Response},
    routing::post,
    Router,
};
use std::{env, sync::Arc, time::Duration};
use subtle::ConstantTimeEq;

const UPSTREAM_TIMEOUT: Duration = Duration::from_secs(30);
const MAX_BODY_BYTES: usize = 1 << 20;

#[derive(Clone)]
struct AppState {
    client: reqwest::Client,
    target: Arc<str>,
    token: Arc<str>,
}

fn env_or(k: &str, def: &str) -> String {
    env::var(k).ok().filter(|v| !v.is_empty()).unwrap_or_else(|| def.to_string())
}

fn authorized(headers: &HeaderMap, token: &str) -> bool {
    headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix("Bearer "))
        .is_some_and(|got| !got.is_empty() && bool::from(got.as_bytes().ct_eq(token.as_bytes())))
}

async fn chat(State(s): State<AppState>, headers: HeaderMap, body: Bytes) -> Response {
    if !authorized(&headers, &s.token) {
        return (StatusCode::UNAUTHORIZED, "unauthorized\n").into_response();
    }
    let resp = match s
        .client
        .post(&*s.target)
        .header(header::CONTENT_TYPE, "application/json")
        .body(body)
        .send()
        .await
    {
        Ok(r) => r,
        Err(_) => return (StatusCode::BAD_GATEWAY, "upstream error\n").into_response(),
    };
    let mut out = Response::builder()
        .status(resp.status())
        .header(header::CACHE_CONTROL, "no-cache");
    if let Some(ct) = resp.headers().get(header::CONTENT_TYPE) {
        out = out.header(header::CONTENT_TYPE, ct.clone());
    }
    // Each upstream chunk is yielded as soon as it arrives; hyper writes it
    // straight to the socket, so SSE is never buffered. Dropping the response
    // (client disconnect) drops the reqwest stream and cancels upstream.
    out.body(Body::from_stream(resp.bytes_stream()))
        .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
}

#[tokio::main]
async fn main() {
    let addr = env_or("ADDR", "127.0.0.1:18082");
    let upstream = env_or("UPSTREAM_URL", "http://127.0.0.1:18080");
    let state = AppState {
        client: reqwest::Client::builder()
            .timeout(UPSTREAM_TIMEOUT)
            .build()
            .expect("build reqwest client"),
        target: format!("{}/v1/chat/completions", upstream.trim_end_matches('/')).into(),
        token: env_or("PROXY_TOKEN", "benchmark-token").into(),
    };
    let app = Router::new()
        .route("/v1/chat/completions", post(chat))
        .layer(DefaultBodyLimit::max(MAX_BODY_BYTES))
        .with_state(state);
    let listener = tokio::net::TcpListener::bind(&addr).await.expect("bind");
    eprintln!("rust-proxy listening on {addr} -> {upstream}");
    axum::serve(listener, app).await.expect("serve");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn auth_matches_go_proxy() {
        let h = |v: &str| {
            let mut m = HeaderMap::new();
            m.insert(header::AUTHORIZATION, v.parse().unwrap());
            m
        };
        assert!(authorized(&h("Bearer benchmark-token"), "benchmark-token"));
        for bad in ["", "Bearer ", "Bearer wrong", "benchmark-token", "Basic benchmark-token"] {
            assert!(!authorized(&h(bad), "benchmark-token"), "{bad:?}");
        }
        assert!(!authorized(&HeaderMap::new(), "benchmark-token"));
    }
}
