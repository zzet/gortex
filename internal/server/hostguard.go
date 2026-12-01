package server

import (
	"net"
	"net/http"
	"strings"
)

// Route-scoped DNS-rebinding guard for the conversation-log routes.
//
// The conversation routes egress raw LLM request/response text, so they
// carry their own check inside the handler, independent of how the
// handler is mounted. It COOPERATES with the --http-auth-token model: a
// request is allowed when EITHER its Host is loopback / explicitly
// allowlisted, OR a valid auth token was presented. An un-authed
// cross-origin / DNS-rebind request to a conversation route is the only
// thing rejected. The command layer's listeners additionally apply the
// same Host rule to every route while no token is configured (and skip it
// when one is, so a token-authed non-loopback deployment keeps working).

// guardConversationRoute reports whether a request to a /v1/conversations*
// route is allowed. It passes when the Host is loopback or in the
// allowlist, or when a valid auth token was presented (tokenOK). Only an
// un-authed, non-loopback, non-allowlisted request is rejected.
func guardConversationRoute(r *http.Request, allow []string, tokenOK bool) bool {
	if tokenOK {
		return true
	}
	return HostAllowed(r.Host, allow)
}

// HostAllowed reports whether host (a request's Host header, possibly
// with a port) is a loopback address/name or appears in the extra
// allowlist. An empty Host is treated as not allowed. The command
// layer's token-less listeners apply it to every request, as their
// DNS-rebinding guard.
func HostAllowed(host string, extra []string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	hostname = strings.TrimSuffix(strings.TrimPrefix(hostname, "["), "]")
	if isLoopbackHost(hostname) {
		return true
	}
	for _, a := range extra {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		// Compare against the bare hostname and the host[:port] as given,
		// so an allowlist entry may name either form.
		if strings.EqualFold(a, hostname) || strings.EqualFold(a, host) {
			return true
		}
	}
	return false
}

// isLoopbackHost reports whether a bare hostname is the loopback name or
// a loopback IP literal (127.0.0.0/8, ::1).
func isLoopbackHost(hostname string) bool {
	if strings.EqualFold(hostname, "localhost") {
		return true
	}
	if ip := net.ParseIP(hostname); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
