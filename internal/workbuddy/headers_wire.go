package workbuddy

import (
	"net/http"
	"strings"
)

// officialWireHeaderNames maps lowercased HTTP header names to the exact wire
// spelling emitted by WorkBuddy desktop 5.13.2 (Node.js / axios / openai-node).
// Go's net/http canonicalizes header keys when using Header.Set, which turns
// x-stainless-* into X-Stainless-* and X-Conversation-ID into
// X-Conversation-Id; rewriting map keys directly preserves the exact Node wire
// spelling over HTTP/1.1 while keeping standard headers (User-Agent,
// Authorization, Content-Type, Accept, etc.) canonical for net/http internals.
var officialWireHeaderNames = map[string]string{
	// Standard / canonical headers kept explicitly canonical
	"accept":                "Accept",
	"accept-encoding":       "Accept-Encoding",
	"accept-language":       "Accept-Language",
	"authorization":         "Authorization",
	"content-encoding":      "Content-Encoding",
	"content-length":        "Content-Length",
	"content-type":          "Content-Type",
	"user-agent":            "User-Agent",
	"x-agent-core":          "X-Agent-Core",
	"x-agent-intent":        "X-Agent-Intent",
	"x-agent-purpose":       "X-Agent-Purpose",
	"x-agent-runtime":       "X-Agent-Runtime",
	"x-agent-type":          "X-Agent-Type",
	"x-auth-method":         "X-Auth-Method",
	"x-auth-refresh-source": "X-Auth-Refresh-Source",
	"x-b3-sampled":          "X-B3-Sampled",
	"x-channel-device-id":   "X-Channel-Device-Id",
	"x-client-platform":     "X-Client-Platform",
	"x-client-product":      "X-Client-Product",
	"x-client-version":      "X-Client-Version",
	"x-device-id":           "X-Device-Id",
	"x-device-name":         "X-Device-Name",
	"x-device-token":        "X-Device-Token",
	"x-domain":              "X-Domain",
	"x-enterprise-id":       "X-Enterprise-Id",
	"x-feature-module":      "X-Feature-Module",
	"x-private-data":        "X-Private-Data",
	"x-product":             "X-Product",
	"x-refresh-token":       "X-Refresh-Token",
	"x-tenant-id":           "X-Tenant-Id",
	"x-user-id":             "X-User-Id",
	"x-userinfo":            "X-Userinfo",
	"x-no-authorization":    "X-No-Authorization",
	"x-no-user-id":          "X-No-User-Id",
	"x-no-enterprise-id":    "X-No-Enterprise-Id",
	"x-no-department-info":  "X-No-Department-Info",
	"x-no-tenant-id":        "X-No-Tenant-Id",

	// Lowercase headers emitted verbatim by openai-node and OTel propagators
	"x-stainless-arch":            "x-stainless-arch",
	"x-stainless-lang":            "x-stainless-lang",
	"x-stainless-os":              "x-stainless-os",
	"x-stainless-package-version": "x-stainless-package-version",
	"x-stainless-retry-count":     "x-stainless-retry-count",
	"x-stainless-runtime":         "x-stainless-runtime",
	"x-stainless-runtime-version": "x-stainless-runtime-version",
	"baggage":                     "baggage",
	"traceparent":                 "traceparent",
	"b3":                          "b3",

	// Mixed-case / uppercase-acronym headers mangled by Go's canonicalizer
	"x-conversation-id":         "X-Conversation-ID",
	"x-conversation-message-id": "X-Conversation-Message-ID",
	"x-conversation-request-id": "X-Conversation-Request-ID",
	"x-request-id":              "X-Request-ID",
	"x-root-request-id":         "X-Root-Request-ID",
	"x-trace-id":                "X-Trace-ID",
	"x-ide-type":                "X-IDE-Type",
	"x-ide-name":                "X-IDE-Name",
	"x-ide-version":             "X-IDE-Version",
	"x-b3-traceid":              "X-B3-TraceId",
	"x-b3-parentspanid":         "X-B3-ParentSpanId",
	"x-b3-spanid":               "X-B3-SpanId",
}

// NormalizeWireHeaderCase rewrites map keys in h in-place to match WorkBuddy
// desktop 5.13.2's exact HTTP/1.1 header spelling. Call this as the final step
// before executing an HTTP/1.1 request, since Header.Set/Get afterwards will
// canonicalize keys again.
func NormalizeWireHeaderCase(h http.Header) {
	if len(h) == 0 {
		return
	}
	type entry struct {
		oldKey string
		newKey string
		vals   []string
	}
	var renames []entry
	for k, vals := range h {
		target, ok := officialWireHeaderNames[strings.ToLower(k)]
		if !ok || target == k {
			continue
		}
		renames = append(renames, entry{oldKey: k, newKey: target, vals: vals})
	}
	for _, r := range renames {
		delete(h, r.oldKey)
		h[r.newKey] = r.vals
	}
}
