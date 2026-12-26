//! Shared-secret authentication for the sidecar's gRPC (and test-sim HTTP) surface.
//!
//! The sidecar listens on the bridge's private network and drives funds-bearing operations, so
//! every request must carry `authorization: Bearer <token>`. The token comes from
//! `RGB_SIDECAR_AUTH_TOKEN`; an empty token is refused at startup (fail-closed) unless the
//! deployment explicitly opts into an insecure local/test setup with
//! `RGB_SIDECAR_ALLOW_INSECURE=true`.

use tonic::metadata::MetadataMap;
use tonic::service::Interceptor;
use tonic::{Request, Status};

pub const AUTH_TOKEN_ENV: &str = "RGB_SIDECAR_AUTH_TOKEN";
pub const ALLOW_INSECURE_ENV: &str = "RGB_SIDECAR_ALLOW_INSECURE";

/// Parse the `RGB_SIDECAR_ALLOW_INSECURE` value: `true` (case-insensitive) or `1`, whitespace
/// trimmed. Matches the Go client's `SidecarAllowInsecureFromEnv` so both ends agree on the
/// escape hatch.
pub fn parse_allow_insecure(value: Option<&str>) -> bool {
    value.is_some_and(|v| {
        let v = v.trim();
        v.eq_ignore_ascii_case("true") || v == "1"
    })
}

/// Resolve the auth token from the environment values of [`AUTH_TOKEN_ENV`] and
/// [`ALLOW_INSECURE_ENV`].
///
/// * non-empty token ⇒ `Ok(Some(token))` (authentication required);
/// * empty token + `allow_insecure == true` ⇒ `Ok(None)` (authentication disabled);
/// * empty token otherwise ⇒ `Err` (fail-closed: refuse to start).
pub fn resolve_auth_token(
    token: Option<String>,
    allow_insecure: bool,
) -> Result<Option<String>, String> {
    let token = token.unwrap_or_default();
    let trimmed = token.trim();
    if !trimmed.is_empty() {
        return Ok(Some(trimmed.to_string()));
    }
    if allow_insecure {
        return Ok(None);
    }
    Err(format!(
        "{AUTH_TOKEN_ENV} is empty: refusing to start an unauthenticated sidecar. Set \
         {AUTH_TOKEN_ENV} to the shared bridge token (sent as `authorization: Bearer <token>`), \
         or set {ALLOW_INSECURE_ENV}=true for a local/test deployment that explicitly allows it."
    ))
}

/// Whether an `authorization` metadata value carries `Bearer <token>`.
pub fn bearer_matches(metadata: &MetadataMap, expected: &str) -> bool {
    let Some(value) = metadata.get("authorization").and_then(|v| v.to_str().ok()) else {
        return false;
    };
    let value = value.trim();
    let Some((scheme, presented)) = value.split_once(' ') else {
        return false;
    };
    if !scheme.eq_ignore_ascii_case("bearer") {
        return false;
    }
    constant_time_eq(presented.trim().as_bytes(), expected.as_bytes())
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (x, y) in a.iter().zip(b) {
        diff |= x ^ y;
    }
    diff == 0
}

/// Tonic interceptor enforcing the bearer token. `token == None` is the explicitly allowed
/// insecure mode and passes every request through.
#[derive(Clone)]
pub struct BearerAuth {
    token: Option<String>,
}

impl BearerAuth {
    pub fn new(token: Option<String>) -> Self {
        Self { token }
    }

    /// Check an HTTP header value map (used by the test-sim HTTP server).
    pub fn allows_header(&self, authorization: Option<&str>) -> bool {
        match &self.token {
            None => true,
            Some(expected) => {
                let Some(value) = authorization else {
                    return false;
                };
                let value = value.trim();
                let Some((scheme, presented)) = value.split_once(' ') else {
                    return false;
                };
                scheme.eq_ignore_ascii_case("bearer")
                    && constant_time_eq(presented.trim().as_bytes(), expected.as_bytes())
            }
        }
    }
}

impl Interceptor for BearerAuth {
    fn call(&mut self, request: Request<()>) -> Result<Request<()>, Status> {
        match &self.token {
            None => Ok(request),
            Some(expected) => {
                if bearer_matches(request.metadata(), expected) {
                    Ok(request)
                } else {
                    Err(Status::unauthenticated(
                        "missing or invalid authorization metadata (expected `Bearer <token>`)",
                    ))
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request_with_auth(value: Option<&str>) -> Request<()> {
        let mut req = Request::new(());
        if let Some(v) = value {
            req.metadata_mut()
                .insert("authorization", v.parse().unwrap());
        }
        req
    }

    #[test]
    fn interceptor_rejects_missing_and_wrong_tokens() {
        let mut auth = BearerAuth::new(Some("s3cret".into()));
        let err = auth.call(request_with_auth(None)).unwrap_err();
        assert_eq!(err.code(), tonic::Code::Unauthenticated);
        let err = auth
            .call(request_with_auth(Some("Bearer wrong")))
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::Unauthenticated);
        let err = auth
            .call(request_with_auth(Some("Basic s3cret")))
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::Unauthenticated);
    }

    #[test]
    fn interceptor_accepts_the_bearer_token() {
        let mut auth = BearerAuth::new(Some("s3cret".into()));
        assert!(auth.call(request_with_auth(Some("Bearer s3cret"))).is_ok());
        assert!(auth.call(request_with_auth(Some("bearer s3cret"))).is_ok());
    }

    #[test]
    fn insecure_mode_is_opt_in_only() {
        assert!(resolve_auth_token(None, false)
            .unwrap_err()
            .contains(ALLOW_INSECURE_ENV));
        assert!(resolve_auth_token(Some("   ".into()), false).is_err());
        assert_eq!(resolve_auth_token(None, true).unwrap(), None);
        assert_eq!(
            resolve_auth_token(Some("tok".into()), false).unwrap(),
            Some("tok".to_string())
        );
    }

    #[test]
    fn allow_insecure_accepts_true_and_one_like_the_go_client() {
        assert!(parse_allow_insecure(Some("true")));
        assert!(parse_allow_insecure(Some("TRUE")));
        assert!(parse_allow_insecure(Some("1")));
        assert!(parse_allow_insecure(Some(" 1 ")));
        assert!(!parse_allow_insecure(Some("")));
        assert!(!parse_allow_insecure(Some("0")));
        assert!(!parse_allow_insecure(Some("yes")));
        assert!(!parse_allow_insecure(None));
    }

    #[test]
    fn header_helper_matches_interceptor() {
        let auth = BearerAuth::new(Some("s3cret".into()));
        assert!(auth.allows_header(Some("Bearer s3cret")));
        assert!(!auth.allows_header(Some("Bearer nope")));
        assert!(!auth.allows_header(None));
        assert!(BearerAuth::new(None).allows_header(None));
    }
}
