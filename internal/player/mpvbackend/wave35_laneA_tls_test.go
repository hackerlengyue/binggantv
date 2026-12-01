package mpvbackend

import "testing"

func TestStartupVerifiesTLSCertificates(t *testing.T) {
	if got := optionValues(t, baseOptions())["tls-verify"]; got != "yes" {
		t.Fatalf("startup tls-verify = %q, want yes", got)
	}
}
