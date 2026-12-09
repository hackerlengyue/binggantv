package scan

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"

	"binggantv/internal/netx"
	"binggantv/internal/source"
)

// scanTemplateErrorMessage is the localized hint APTV shows for a malformed
// scan URL template or candidate (Ch. 5.9.3 / 14.2): "备扫链接格式有误".
const scanTemplateErrorMessage = "备扫链接格式有误"

// ConfigurationErrorReason enumerates invalid scan configuration causes
// (APTV Ch. 5.9.3 & 14.2, ScanChannelConfigurationError).
type ConfigurationErrorReason string

const (
	ConfigurationReasonEmptyTemplate       ConfigurationErrorReason = "emptyTemplate"
	ConfigurationReasonInvalidTemplate     ConfigurationErrorReason = "invalidTemplate"
	ConfigurationReasonTooManyCandidates   ConfigurationErrorReason = "tooManyCandidates"
	ConfigurationReasonInvalidUserAgent    ConfigurationErrorReason = "invalidUserAgent"
	ConfigurationReasonInvalidProxy        ConfigurationErrorReason = "invalidProxy"
	ConfigurationReasonInvalidConcurrency  ConfigurationErrorReason = "invalidConcurrency"
	ConfigurationReasonInvalidTimeout      ConfigurationErrorReason = "invalidTimeout"
	ConfigurationReasonInvalidMode         ConfigurationErrorReason = "invalidMode"
	ConfigurationReasonInvalidURL          ConfigurationErrorReason = "invalidURL"
	ConfigurationReasonInvalidCandidateCap ConfigurationErrorReason = "invalidCandidateLimit"
	ConfigurationReasonInvalidHeader       ConfigurationErrorReason = "invalidHeader"
)

// ConfigurationError reports an invalid scan configuration. Configuration
// failures never start probing and are returned with PhaseIdle.
type ConfigurationError struct {
	Reason ConfigurationErrorReason
	Detail string
	Err    error
}

func (e *ConfigurationError) Error() string {
	if e == nil {
		return ""
	}
	msg := e.Detail
	if msg == "" {
		if e.Err != nil {
			msg = e.Err.Error()
		} else {
			msg = string(e.Reason)
		}
	}
	switch e.Reason {
	case ConfigurationReasonEmptyTemplate, ConfigurationReasonInvalidTemplate,
		ConfigurationReasonTooManyCandidates, ConfigurationReasonInvalidURL,
		ConfigurationReasonInvalidCandidateCap:
		return scanTemplateErrorMessage + ": " + msg
	}
	return msg
}

func (e *ConfigurationError) Unwrap() error { return e.Err }

// ProbeErrorReason enumerates HTTP probe failures (APTV Ch. 5.9.3 & 14.2,
// ScanChannelHTTPProbeError).
type ProbeErrorReason string

const (
	ProbeReasonTimeout           ProbeErrorReason = "timeout"
	ProbeReasonDNSFailed         ProbeErrorReason = "dnsFailed"
	ProbeReasonConnectionRefused ProbeErrorReason = "connectionRefused"
	ProbeReasonTLSFailed         ProbeErrorReason = "tlsFailed"
	ProbeReasonHTTPStatus        ProbeErrorReason = "httpStatus"
	ProbeReasonRequestFailed     ProbeErrorReason = "requestFailed"
)

// ProbeError reports one HTTP probe failure. Err keeps the underlying
// transport/content error reachable through errors.Is/errors.As.
type ProbeError struct {
	Reason ProbeErrorReason
	// StatusCode is set for httpStatus failures.
	StatusCode int
	Detail     string
	Err        error
}

func (e *ProbeError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return e.Detail
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return string(e.Reason)
}

func (e *ProbeError) Unwrap() error { return e.Err }

// MediaProbeErrorReason enumerates media probe failures (APTV Ch. 5.9.3 &
// 14.2, ScanChannelMediaProbeError).
type MediaProbeErrorReason string

const (
	MediaProbeReasonFFprobeUnavailable MediaProbeErrorReason = "ffprobeUnavailable"
	MediaProbeReasonTimeout            MediaProbeErrorReason = "timeout"
	MediaProbeReasonNoMediaStream      MediaProbeErrorReason = "noMediaStream"
	MediaProbeReasonDecodeFailed       MediaProbeErrorReason = "decodeFailed"
	MediaProbeReasonInvalidOutput      MediaProbeErrorReason = "invalidOutput"
	MediaProbeReasonExecFailed         MediaProbeErrorReason = "execFailed"
	MediaProbeReasonCancelled          MediaProbeErrorReason = "cancelled"
)

// MediaProbeError reports one media probe (ffprobe) failure. noMediaStream
// errors wrap ErrNoMediaStream so existing errors.Is checks keep working.
type MediaProbeError struct {
	Reason MediaProbeErrorReason
	Detail string
	Err    error
}

func (e *MediaProbeError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return e.Detail
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return string(e.Reason)
}

func (e *MediaProbeError) Unwrap() error { return e.Err }

// newTemplateConfigurationError maps a template expander failure into the
// configuration domain while keeping the *ExpansionError reachable.
func newTemplateConfigurationError(err error) *ConfigurationError {
	reason := ConfigurationReasonInvalidTemplate
	var expansionErr *ExpansionError
	if errors.As(err, &expansionErr) {
		switch expansionErr.Kind {
		case ExpansionEmptyTemplate:
			reason = ConfigurationReasonEmptyTemplate
		case ExpansionTooManyCandidates:
			reason = ConfigurationReasonTooManyCandidates
		case ExpansionInvalidMaximumCandidateCount:
			reason = ConfigurationReasonInvalidCandidateCap
		}
	}
	return &ConfigurationError{Reason: reason, Detail: err.Error(), Err: err}
}

// newCandidateConfigurationError reports the candidate whose URL was rejected.
func newCandidateConfigurationError(index int, err error) *ConfigurationError {
	return &ConfigurationError{
		Reason: ConfigurationReasonInvalidURL,
		Detail: fmt.Sprintf("scan candidate %d: %v", index+1, err),
		Err:    err,
	}
}

// newProbeTransportError classifies a request/transport failure of HTTPProbe.
func newProbeTransportError(err error) *ProbeError {
	if err == nil {
		return nil
	}
	err = source.ScrubURLError(err)
	return &ProbeError{
		Reason: probeErrorReason(err),
		Detail: fmt.Sprintf("HTTP media probe: %v", err),
		Err:    err,
	}
}

// newProbeContentError distinguishes a body-read timeout from other failures
// to read or recognize the media sample.
func newProbeContentError(err error) error {
	if err == nil {
		return nil
	}
	reason := ProbeReasonRequestFailed
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		netx.MatchesSocketError(err, syscall.ETIMEDOUT) || (errors.As(err, &netErr) && netErr.Timeout()) {
		reason = ProbeReasonTimeout
	}
	return &ProbeError{Reason: reason, Detail: err.Error(), Err: err}
}

// probeErrorReason maps a transport error onto the probe reason taxonomy.
func probeErrorReason(err error) ProbeErrorReason {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || netx.MatchesSocketError(err, syscall.ETIMEDOUT) {
		return ProbeReasonTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ProbeReasonDNSFailed
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ProbeReasonTimeout
	}
	if netx.MatchesSocketError(err, syscall.ECONNREFUSED) {
		return ProbeReasonConnectionRefused
	}
	if isTLSError(err) {
		return ProbeReasonTLSFailed
	}
	if netx.MatchesSocketError(err, syscall.ECONNRESET) || netx.MatchesSocketError(err, syscall.ECONNABORTED) ||
		netx.MatchesSocketError(err, syscall.EHOSTUNREACH) || netx.MatchesSocketError(err, syscall.ENETUNREACH) {
		return ProbeReasonRequestFailed
	}
	// Some transports only forward a text description of the error.
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "connection refused") || strings.Contains(lower, "actively refused") {
		return ProbeReasonConnectionRefused
	}
	if strings.Contains(lower, "tls:") || strings.Contains(lower, "x509:") || strings.Contains(lower, "certificate") {
		return ProbeReasonTLSFailed
	}
	return ProbeReasonRequestFailed
}

// isTLSError reports whether err is a TLS handshake or certificate failure.
func isTLSError(err error) bool {
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return true
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return true
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return true
	}
	var certInvalid x509.CertificateInvalidError
	return errors.As(err, &certInvalid)
}

// classifyMediaProbeError maps a media probe failure into the media domain.
// Errors that are already typed are returned unchanged.
func classifyMediaProbeError(err error) error {
	if err == nil {
		return nil
	}
	var typed *MediaProbeError
	if errors.As(err, &typed) {
		return err
	}
	switch {
	case errors.Is(err, ErrNoMediaStream):
		return &MediaProbeError{Reason: MediaProbeReasonNoMediaStream, Detail: err.Error(), Err: ErrNoMediaStream}
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		return &MediaProbeError{Reason: MediaProbeReasonTimeout, Detail: err.Error(), Err: err}
	case errors.Is(err, context.Canceled):
		return &MediaProbeError{Reason: MediaProbeReasonCancelled, Detail: err.Error(), Err: err}
	case errors.Is(err, errFFprobeOutputLimit):
		return &MediaProbeError{Reason: MediaProbeReasonInvalidOutput, Detail: err.Error(), Err: err}
	}
	// Process failures (exec.ExitError), bad metadata, and unclassified ffprobe
	// errors all collapse into the execution domain.
	return &MediaProbeError{Reason: MediaProbeReasonExecFailed, Detail: err.Error(), Err: err}
}
