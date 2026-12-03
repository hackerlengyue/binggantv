package dlna

// Review #10 regression coverage (findings 3-5): the shared strict XML 1.0
// Fifth Edition + Namespaces 1.0 reader used by DIDL-Lite validation/title
// extraction and SOAP envelope validation.
//  3. Fifth Edition names (U+10400, U+0370, U+200C) are accepted.
//  4. XML 1.0 Char validity, numeric character references, attribute
//     whitespace separators, and UTF-8 validity in comments/PIs are enforced.
//  5. SOAP rejects undeclared prefixes and enforces Header/Body order.

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const review10Stream = "http://192.168.1.20:8080/live"

// TestReview10FifthEditionNamesAccepted covers finding 3: valid XML 1.0 Fifth
// Edition NameStartChar/NameChar runes (U+10400, U+0370, U+200C/U+200D) are
// accepted in DIDL element and attribute names, DIDL title extraction, and
// SOAP envelope validation, where encoding/xml previously rejected them.
func TestReview10FifthEditionNamesAccepted(t *testing.T) {
	const fifthAttribute = "<DIDL-Lite><item \U00010400=\"value\"><title>Fifth</title></item></DIDL-Lite>"
	const fifthElement = "<DIDL-Lite><item><Ͱtitle>Fifth</Ͱtitle></item></DIDL-Lite>"
	const joinedPrefix = "<DIDL-Lite xmlns:‌x=\"urn:fifth\"><‌x:item><title>Fifth</title></‌x:item></DIDL-Lite>"
	const joinedLocal = "<DIDL-Lite><item><ti‍tle>Fifth</ti‍tle></item></DIDL-Lite>"

	for _, tc := range []struct {
		name      string
		metadata  string
		wantTitle string
	}{
		{"U+10400 attribute name", fifthAttribute, "Fifth"},
		{"U+0370 element name", fifthElement, ""},
		{"U+200C prefix", joinedPrefix, "Fifth"},
		{"U+200D local name", joinedLocal, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeCurrentURIMetaData(tc.metadata); got != tc.metadata {
				t.Fatalf("sanitizeCurrentURIMetaData = %q, want the fifth-edition document preserved", got)
			}
			run := &receiverRun{}
			if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
				"CurrentURI":         review10Stream,
				"CurrentURIMetaData": tc.metadata,
			}); fault != nil {
				t.Fatalf("SetAVTransportURI fault: %+v", fault)
			}
			if run.uriMetaData != tc.metadata {
				t.Fatalf("stored metadata = %q, want the document preserved", run.uriMetaData)
			}
			if got := run.media.Title; got != tc.wantTitle {
				t.Fatalf("stored title = %q, want %q", got, tc.wantTitle)
			}
			if got := metadataTitle(tc.metadata); got != tc.wantTitle {
				t.Fatalf("metadataTitle = %q, want %q", got, tc.wantTitle)
			}
		})
	}

	// The same tokenizer validates SOAP envelopes, so a Fifth Edition name in
	// the action element and its arguments must decode instead of faulting.
	const actionType = "urn:schemas-upnp-org:service:AVTransport:1"
	const fifthArg = "\U00010400Arg"
	envelope := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
		`<s:Body><u:Play xmlns:u="` + actionType + `"><` + fifthArg + `>1</` + fifthArg + `></u:Play></s:Body></s:Envelope>`
	message, err := decodeSOAP([]byte(envelope))
	if err != nil {
		t.Fatalf("decodeSOAP rejected fifth-edition names: %v", err)
	}
	if message.XMLName.Local != "Play" || message.XMLName.Space != actionType {
		t.Fatalf("action name = %+v, want {urn:...AVTransport:1 Play}", message.XMLName)
	}
	if !strings.Contains(message.Inner, "\U00010400Arg") {
		t.Fatalf("action inner XML lost the fifth-edition name: %q", message.Inner)
	}
}

// TestReview10MetadataTitlePathSemantics locks the "item>title" /
// "container>title" extraction to the encoding/xml behaviour the strict reader
// replaced: paths match direct children of the DIDL root only, the last match
// wins (even an empty one), and an empty item title falls back to container.
func TestReview10MetadataTitlePathSemantics(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata string
		want     string
	}{
		{"last direct item wins", "<DIDL-Lite><item><title>First</title></item><item><title>Second</title></item></DIDL-Lite>", "Second"},
		{"later empty title overwrites", "<DIDL-Lite><item><title>First</title></item><item><title></title></item></DIDL-Lite>", ""},
		{"nested item is not a direct child", "<DIDL-Lite><item><item><title>Deep</title></item></item></DIDL-Lite>", ""},
		{"wrapper is not the root", "<DIDL-Lite><wrap><item><title>Wrapped</title></item></wrap></DIDL-Lite>", ""},
		{"non-empty item wins over container", "<DIDL-Lite><item><title>Item</title></item><container><title>Container</title></container></DIDL-Lite>", "Item"},
		{"empty item falls back to container", "<DIDL-Lite><item><title></title></item><container><title>Container</title></container></DIDL-Lite>", "Container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := metadataTitle(tc.metadata); got != tc.want {
				t.Fatalf("metadataTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestReview10StrictXMLCharacterValidity covers finding 4: both DIDL and SOAP
// reject malformed XML that encoding/xml tolerated: adjacent attributes
// without whitespace, character references to non-Char code points, named
// entities beyond the five predefined ones, and invalid UTF-8 inside comments
// and processing instructions.
func TestReview10StrictXMLCharacterValidity(t *testing.T) {
	soap := func(inner string) string {
		return `<Envelope><Body><Get>` + inner + `</Get></Body></Envelope>`
	}
	for _, tc := range []struct {
		name string
		soap string
		didl string
	}{
		{
			name: "adjacent attributes without whitespace",
			soap: `<Envelope><Body><Get id="1"parentID="0"/></Body></Envelope>`,
			didl: `<DIDL-Lite><item id="1"parentID="0"/></DIDL-Lite>`,
		},
		{
			name: "hex surrogate character reference",
			soap: soap(`&#xD800;`),
			didl: `<DIDL-Lite><item>&#xD800;</item></DIDL-Lite>`,
		},
		{
			name: "decimal surrogate character reference",
			soap: soap(`&#55296;`),
			didl: `<DIDL-Lite><item>&#55296;</item></DIDL-Lite>`,
		},
		{
			name: "character reference to NUL",
			soap: soap(`&#x0;`),
			didl: `<DIDL-Lite><item>&#x0;</item></DIDL-Lite>`,
		},
		{
			name: "character reference to FFFE",
			soap: soap(`&#xFFFE;`),
			didl: `<DIDL-Lite><item>&#xFFFE;</item></DIDL-Lite>`,
		},
		{
			name: "character reference to FFFF",
			soap: soap(`&#xFFFF;`),
			didl: `<DIDL-Lite><item>&#xFFFF;</item></DIDL-Lite>`,
		},
		{
			name: "character reference beyond Unicode",
			soap: soap(`&#x110000;`),
			didl: `<DIDL-Lite><item>&#x110000;</item></DIDL-Lite>`,
		},
		{
			name: "decimal character reference beyond Unicode",
			soap: soap(`&#1114112;`),
			didl: `<DIDL-Lite><item>&#1114112;</item></DIDL-Lite>`,
		},
		{
			name: "undeclared named entity",
			soap: soap(`&nbsp;`),
			didl: `<DIDL-Lite><item>&nbsp;</item></DIDL-Lite>`,
		},
		{
			name: "invalid UTF-8 in comment",
			soap: "<Envelope><Body><Get/></Body><!--\xff--></Envelope>",
			didl: "<DIDL-Lite><!--\xff--></DIDL-Lite>",
		},
		{
			name: "invalid UTF-8 in processing instruction",
			soap: `<Envelope><Body><Get/></Body><?pi ` + "\xff" + `?></Envelope>`,
			didl: `<DIDL-Lite><?pi ` + "\xff" + `?></DIDL-Lite>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeSOAP([]byte(tc.soap)); err == nil {
				t.Fatalf("decodeSOAP accepted malformed SOAP: %q", tc.soap)
			}
			if got := sanitizeCurrentURIMetaData(tc.didl); got != "" {
				t.Fatalf("sanitizeCurrentURIMetaData accepted malformed DIDL: %q", got)
			}
			if got := metadataTitle(tc.didl); got != "" {
				t.Fatalf("metadataTitle extracted %q from malformed DIDL", got)
			}
		})
	}

	// Positive controls: valid character references, comments, and PIs stay
	// accepted, so the rejection above is not over-broad.
	validDIDL := "<DIDL-Lite><!-- valid é comment --><?pi valid data?><item><title>A&#x1F600;B&#x10400;C &amp; D</title></item></DIDL-Lite>"
	if got := sanitizeCurrentURIMetaData(validDIDL); got != validDIDL {
		t.Fatalf("valid DIDL with references/comments/PI rejected: %q", got)
	}
	if got := metadataTitle(validDIDL); got != "A\U0001F600B\U00010400C & D" {
		t.Fatalf("metadataTitle = %q, want decoded references", got)
	}
	if _, err := decodeSOAP([]byte(`<Envelope><Body><Get a="1" b="2"/></Body></Envelope>`)); err != nil {
		t.Fatalf("valid SOAP with separated attributes rejected: %v", err)
	}
}

// TestReview10SOAPEnvelopeGrammar covers finding 5: undeclared prefixes on
// Header/Body/descendants are rejected, and SOAP 1.1 §4 ordering is enforced
// (optional single Header first, exactly one Body, extensions after Body).
func TestReview10SOAPEnvelopeGrammar(t *testing.T) {
	const (
		transport = "urn:schemas-upnp-org:service:AVTransport:1"
		envelope  = "http://schemas.xmlsoap.org/soap/envelope/"
	)
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "undeclared Body prefix",
			body: `<Envelope><x:Body><Action/></x:Body></Envelope>`,
		},
		{
			name: "undeclared Header prefix",
			body: `<Envelope><x:Header/><Body><Get/></Body></Envelope>`,
		},
		{
			name: "undeclared descendant prefix",
			body: `<Envelope><Body><u:Play xmlns:u="` + transport + `"><x:Arg/></u:Play></Body></Envelope>`,
		},
		{
			name: "undeclared attribute prefix",
			body: `<Envelope><Body><u:Play xmlns:u="` + transport + `" x:id="1"/></Body></Envelope>`,
		},
		{
			name: "Header after Body",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Body><Get/></s:Body><s:Header/></s:Envelope>`,
		},
		{
			name: "multiple Headers",
			body: `<Envelope><Header/><Header/><Body><Get/></Body></Envelope>`,
		},
		{
			name: "multiple Bodies",
			body: `<Envelope><Body><Get/></Body><Body><Get/></Body></Envelope>`,
		},
		{
			name: "extension before Body",
			body: `<Envelope><Extra/><Body><Get/></Body></Envelope>`,
		},
		{
			name: "Header after extension and Body",
			body: `<Envelope><Body><Get/></Body><Extra/><Header/></Envelope>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if message, err := decodeSOAP([]byte(tc.body)); err == nil {
				t.Fatalf("decodeSOAP accepted invalid envelope: %+v", message)
			}
		})
	}

	// Positive controls: alternate prefixes bound to the envelope namespace, a
	// leading Header with a namespace-qualified entry, a namespace-qualified
	// extension after Body, and an unqualified envelope all remain valid.
	valid := `<s:Envelope xmlns:s="` + envelope + `" xmlns:e="` + envelope + `" xmlns:x="urn:alt">` +
		`<e:Header><h:Auth xmlns:h="urn:test">ok</h:Auth></e:Header>` +
		`<e:Body><u:Play xmlns:u="` + transport + `"><InstanceID>0</InstanceID></u:Play></e:Body>` +
		`<x:Extension/></s:Envelope>`
	message, err := decodeSOAP([]byte(valid))
	if err != nil {
		t.Fatalf("decodeSOAP rejected a valid envelope with extensions: %v", err)
	}
	if message.XMLName.Local != "Play" || message.XMLName.Space != transport {
		t.Fatalf("action name = %+v, want the transport Play action", message.XMLName)
	}
	if _, err := decodeSOAP([]byte(`<Envelope><Body><Get/></Body></Envelope>`)); err != nil {
		t.Fatalf("decodeSOAP rejected an unqualified envelope: %v", err)
	}
	if _, err := decodeSOAP([]byte(`<?xml version="1.0"?><s:Envelope xmlns:s="` + envelope + `"><s:Body><u:Play xmlns:u="` + transport + `"/></s:Body></s:Envelope>`)); err != nil {
		t.Fatalf("decodeSOAP rejected the leading XML declaration: %v", err)
	}

	// The receiver must answer an undeclared-prefix envelope with Invalid Args
	// instead of executing the action.
	addr := secStartReceiver(t, &Receiver{OnReceive: func(ReceivedMedia) {}})
	raw := `<Envelope><x:Body><u:Play xmlns:u="` + transport + `"/></x:Body></Envelope>`
	status, code := review10RawSOAP(t, addr, transport, "Play", raw)
	if status != 500 || code != 402 {
		t.Fatalf("undeclared-prefix envelope = HTTP %d code %d, want 500/402", status, code)
	}
}

// review10RawSOAP posts one caller-supplied SOAP envelope verbatim and returns
// the HTTP status plus the UPnP fault code (0 on success).
func review10RawSOAP(t *testing.T, addr, serviceType, action, body string) (int, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+avTransportPath+"/control", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+serviceType+"#"+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("raw SOAP POST: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read raw SOAP response: %v", err)
	}
	message, err := decodeSOAP(raw)
	if err != nil {
		t.Fatalf("decode raw SOAP response: %v", err)
	}
	if message.XMLName.Local != "Fault" {
		return resp.StatusCode, 0
	}
	var fault *SOAPFault
	if !errors.As(decodeSOAPFault(action, message), &fault) {
		t.Fatalf("fault has no UPnP error code: %s", raw)
	}
	return resp.StatusCode, fault.Code
}
