package rgb20

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// ErrTransportEndpointRejected marks an invoice transport rejected by the outbound security
// policy (insecure scheme, loopback/private/metadata address). It is not retryable.
var ErrTransportEndpointRejected = errors.New("transport endpoint rejected by security policy")

const (
	// defaultWithdrawDeliveryMaxAttempts caps the total delivery attempts for one withdrawal.
	defaultWithdrawDeliveryMaxAttempts = 5
	// transportLookupTimeout bounds DNS resolution during target validation.
	transportLookupTimeout = 5 * time.Second
)

// ValidateGatewayEndpoint rejects insecure (http/rpc) gateway URLs unless explicitly allowed.
// It is called both at startup config validation and when constructing an Adapter.
func ValidateGatewayEndpoint(raw string, allowInsecureHTTP bool) error {
	return validateOutboundHTTPEndpoint("transportGateway", raw, allowInsecureHTTP)
}

// ValidateConsignmentPublishEndpoint applies the same scheme policy to the configured
// consignment upload URL: https (or rpcs, normalized to https) by default; plain http/rpc only
// with the explicit insecure flag.
func ValidateConsignmentPublishEndpoint(raw string, allowInsecureHTTP bool) error {
	return validateOutboundHTTPEndpoint("consignmentPublish.url", raw, allowInsecureHTTP)
}

func validateOutboundHTTPEndpoint(field, raw string, allowInsecureHTTP bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s %q: invalid URL", field, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "rpcs":
		return nil
	case "http", "rpc":
		if allowInsecureHTTP {
			return nil
		}
		return fmt.Errorf("%s %q uses plaintext %s: use https/rpcs, or set "+
			"rgb20.allowInsecureGatewayHTTP=true only for a trusted internal gateway", field, raw, u.Scheme)
	default:
		return fmt.Errorf("%s %q: unsupported scheme %q", field, raw, u.Scheme)
	}
}

// ValidateSidecarAddr requires unix sockets or loopback TCP for the plaintext sidecar gRPC
// transport. Non-loopback TCP requires allowInsecureSidecarTCP=true.
func ValidateSidecarAddr(addr string, allowInsecureTCP bool) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil
	}
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "unix://") {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("sidecarAddr %q: invalid host:port (%v)", addr, err)
	}
	if isLoopbackHost(host) {
		return nil
	}
	if allowInsecureTCP {
		return nil
	}
	return fmt.Errorf("sidecarAddr %q: plaintext gRPC over non-loopback TCP is not allowed; "+
		"use a unix socket or loopback address, or set rgb20.allowInsecureSidecarTCP=true "+
		"only for a trusted network", addr)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// withdrawDeliveryOptions carries the security/retry policy for one withdrawal delivery.
type withdrawDeliveryOptions struct {
	allowInsecureTransports bool
	allowedGatewayEndpoint  string
	maxAttempts             int
}

func (o withdrawDeliveryOptions) attempts() int {
	if o.maxAttempts <= 0 {
		return defaultWithdrawDeliveryMaxAttempts
	}
	return o.maxAttempts
}

// validateTransportEndpoint validates a normalized endpoint against the outbound policy:
// only https (from https/rpcs) unless allowInsecureTransports is set; resolved targets must
// be public addresses unless the endpoint equals the operator-configured gateway endpoint or
// allowInsecureTransports is set.
func validateTransportEndpoint(ctx context.Context, endpoint string, opts withdrawDeliveryOptions) error {
	if opts.allowedGatewayEndpoint != "" && endpoint == opts.allowedGatewayEndpoint {
		// The operator-configured gateway was validated by ValidateGatewayEndpoint.
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%w: invalid endpoint %q", ErrTransportEndpointRejected, endpoint)
	}
	if !opts.allowInsecureTransports && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: insecure scheme %q (use https/rpcs or enable allowInsecureTransports for tests)",
			ErrTransportEndpointRejected, u.Scheme)
	}
	if opts.allowInsecureTransports {
		return nil
	}
	host := u.Hostname()
	ips := []net.IP{}
	if ip := net.ParseIP(host); ip != nil {
		ips = append(ips, ip)
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		lookupCtx, cancel := context.WithTimeout(ctx, transportLookupTimeout)
		defer cancel()
		addrs, lookupErr := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
		if lookupErr != nil {
			return fmt.Errorf("%w: resolve %q: %v", ErrTransportEndpointRejected, host, lookupErr)
		}
		for _, addr := range addrs {
			ips = append(ips, addr.IP)
		}
	}
	if len(ips) == 0 {
		return fmt.Errorf("%w: %q has no addresses", ErrTransportEndpointRejected, host)
	}
	for _, ip := range ips {
		if isDisallowedTransportIP(ip) {
			return fmt.Errorf("%w: %q resolves to disallowed address %s", ErrTransportEndpointRejected, host, ip)
		}
	}
	return nil
}

func isDisallowedTransportIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// 0.0.0.0/8 and carrier-grade NAT 100.64.0.0/10.
		if v4[0] == 0 {
			return true
		}
		if v4[0] == 100 && v4[1]&0xc0 == 64 {
			return true
		}
	}
	return false
}
