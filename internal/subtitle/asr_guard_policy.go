package subtitle

import (
	"net/http"
	"net/url"
	"reflect"
	"unsafe"

	"binggantv/internal/source"
)

// The source package deliberately keeps the proxy selector captured by
// WithRestrictedDialGuard private: the guard's proxied side must read the
// proxy decision from the request context instead of re-running a stateful
// policy. ASR model downloads still have to install the exact same selector on
// the pinned proxy transport. Replacing it with a fresh system-proxy selector
// would silently override a caller's fixed proxy or direct-only policy, so the
// captured function value is read back through its declared struct field.
//
// This is deliberately narrow and fail-closed: the layer must be the source
// guard type at its known package path, the field must exist with the expected
// func type, and any mismatch reports "not inspectable". The caller then
// refuses the download rather than guessing a different proxy policy.
const (
	asrSourcePackagePath       = "binggantv/internal/source"
	asrSourceGuardTypeName     = "restrictedDialTransport"
	asrSourceGuardPolicyField  = "policy"
	asrSourceGuardMaxWrapDepth = 16
)

// asrGuardedProxyPolicy recovers the exact forward-proxy selector captured by
// source.WithRestrictedDialGuard, including a nil selector for a direct-only
// caller transport. It reports ok=false when the stack is not a guarded stack
// (a plain *http.Transport is handled by the caller) or when the guard cannot
// be inspected.
func asrGuardedProxyPolicy(rt http.RoundTripper) (func(*http.Request) (*url.URL, error), bool) {
	for depth := 0; rt != nil && depth < asrSourceGuardMaxWrapDepth; depth++ {
		typ := reflect.TypeOf(rt)
		if typ != nil && typ.Kind() == reflect.Pointer {
			elem := typ.Elem()
			if elem.PkgPath() == asrSourcePackagePath && elem.Name() == asrSourceGuardTypeName {
				return asrReadGuardedProxyPolicy(rt)
			}
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return nil, false
		}
		rt = unwrapper.Unwrap()
	}
	return nil, false
}

// asrGuardedProxyPolicyType is the exact field type the source guard captures.
// Checking only reflect.Func would accept a future field with a different
// signature and then read it as this function type, so the comparison is by
// exact type identity.
var asrGuardedProxyPolicyType = reflect.TypeOf((func(*http.Request) (*url.URL, error))(nil))

func asrReadGuardedProxyPolicy(rt http.RoundTripper) (func(*http.Request) (*url.URL, error), bool) {
	value := reflect.ValueOf(rt)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return nil, false
	}
	field := value.Elem().FieldByName(asrSourceGuardPolicyField)
	if !field.IsValid() || !field.CanAddr() || field.Type() != asrGuardedProxyPolicyType {
		return nil, false
	}
	if field.IsNil() {
		// Direct-only caller transport: the guard captured a nil selector and
		// never routes through a proxy.
		return nil, true
	}
	// Field values obtained through reflection keep the read-only flag, which
	// blocks Value.Call. Reading the value itself from its stable address keeps
	// the closure (and any captured policy state) intact.
	policy := *(*func(*http.Request) (*url.URL, error))(unsafe.Pointer(field.UnsafeAddr()))
	return policy, true
}

// asrDownloadProxyPolicy returns the caller stack's exact forward-proxy policy
// and whether the stack could be inspected at all. A direct-only stack reports
// (nil, true); an opaque custom RoundTripper reports (nil, false) so production
// downloads fail closed instead of letting it bypass destination binding.
func asrDownloadProxyPolicy(client *http.Client) (func(*http.Request) (*url.URL, error), bool) {
	if client == nil {
		return nil, true
	}
	rt := client.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	if policy, ok := asrGuardedProxyPolicy(rt); ok || source.IsRestrictedDialGuarded(&http.Client{Transport: rt}) {
		if ok {
			return policy, true
		}
		// The client is guarded but the guard layer was not found by the
		// structural walk (for example because the source layout changed).
		return nil, false
	}
	base := source.BaseHTTPTransport(rt)
	if base == nil {
		return nil, false
	}
	return base.Proxy, true
}
