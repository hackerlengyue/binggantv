package dlna

// Wave-5 Lane W5-7 Codex review #11 regression coverage for findings 4-7:
//   4. Strict XML text accumulation and raw inner XML are linear in the input
//      size instead of copying an ever-growing prefix.
//   5. SOAP arguments and response values decode from the already-validated
//      strict XML tree, so XML 1.0 Fifth Edition names are accepted.
//   6. Header/Body are matched in the Envelope's namespace; SOAP 1.1 §4 header
//      entries and post-Body extensions must be namespace-qualified.
//   7. PI targets cannot contain a colon, a declared encoding must describe the
//      UTF-8 byte stream, and literal attribute whitespace is normalized while
//      character references are preserved.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// wave5Review11FifthPrefix is a valid XML 1.0 Fifth Edition NameStartChar that
// encoding/xml rejects.
const wave5Review11FifthPrefix = "\U00010400"

// TestWave5Review11StrictXMLWorkIsLinear covers finding 4: accumulating an
// element's text one run at a time and copying raw inner XML at every nesting
// level were both quadratic. The allocation budget here is far below what the
// old code spent on the same inputs.
func TestWave5Review11StrictXMLWorkIsLinear(t *testing.T) {
	t.Run("entity-heavy text accumulates once", func(t *testing.T) {
		const runs = 2000 // 10000 separate character-data runs
		var src strings.Builder
		src.Grow(runs*len("x&#65;y&#66;z") + 8)
		src.WriteString("<r>")
		for range runs {
			src.WriteString("x&#65;y&#66;z")
		}
		src.WriteString("</r>")
		input := []byte(src.String())
		want := strings.Repeat("xAyBz", runs)

		var doc *strictXMLDocument
		allocated := wave5Review11AllocBytes(func() {
			var err error
			doc, err = parseStrictXML(input)
			if err != nil {
				t.Fatalf("parseStrictXML: %v", err)
			}
		})
		if len(doc.Root.Nodes) != 1 || doc.Root.Nodes[0].Kind != strictXMLNodeText {
			t.Fatalf("text runs did not coalesce: %d nodes", len(doc.Root.Nodes))
		}
		if got := doc.Root.Nodes[0].Data; got != want {
			t.Fatalf("text = %d bytes, want %d", len(got), len(want))
		}
		if limit := uint64(8 << 20); allocated > limit {
			t.Fatalf("parsing %d bytes of text runs allocated %d bytes, want <= %d (quadratic accumulation)",
				len(input), allocated, limit)
		}
	})

	t.Run("nested raw inner XML is referenced not copied", func(t *testing.T) {
		const depth = 400
		inner := strings.Repeat("q", 64<<10)
		for range depth {
			inner = "<e>" + inner + "</e>"
		}
		input := []byte(inner)
		var doc *strictXMLDocument
		allocated := wave5Review11AllocBytes(func() {
			var err error
			doc, err = parseStrictXML(input)
			if err != nil {
				t.Fatalf("parseStrictXML: %v", err)
			}
		})
		// Walk to the deepest element and confirm the raw inner slice points at
		// the original text.
		element := doc.Root
		for range depth - 1 {
			if len(element.Nodes) != 1 || element.Nodes[0].Kind != strictXMLNodeElement {
				t.Fatalf("unexpected nested shape at depth")
			}
			element = element.Nodes[0].Element
		}
		if got := string(element.rawInner); got != strings.Repeat("q", 64<<10) {
			t.Fatalf("deepest raw inner = %d bytes, want %d", len(got), 64<<10)
		}
		if limit := uint64(8 << 20); allocated > limit {
			t.Fatalf("parsing %d nested bytes allocated %d bytes, want <= %d (per-level copying)",
				len(input), allocated, limit)
		}
	})
}

// wave5Review11AllocBytes reports the Go heap bytes allocated while f runs.
func wave5Review11AllocBytes(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestWave5Review11ReceiverDecodesFifthEditionArguments covers finding 5 on the
// receiver side: a valid Fifth Edition name inside the action element is
// accepted after strict validation instead of faulting when the arguments were
// reparsed with encoding/xml.
func TestWave5Review11ReceiverDecodesFifthEditionArguments(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	extra := `<Extra xmlns:` + wave5Review11FifthPrefix + `="urn:test" ` +
		wave5Review11FifthPrefix + `:id="1">x</Extra>`
	envelope := string(BuildSOAPEnvelope(avTransportType, "GetTransportInfo", instanceZero+extra))
	status, code := review10RawSOAP(t, addr, avTransportType, "GetTransportInfo", envelope)
	if status != http.StatusOK || code != 0 {
		t.Fatalf("Fifth Edition argument = HTTP %d code %d, want 200/0", status, code)
	}
}

// TestWave5Review11ClientDecodesFifthEditionResponses covers finding 5 on the
// client side: response values and SOAP faults are read from the strict tree,
// so Fifth Edition names in the payload no longer fail the response decode.
func TestWave5Review11ClientDecodesFifthEditionResponses(t *testing.T) {
	fifth := wave5Review11FifthPrefix
	decorate := func(local, value string) string {
		return "<" + local + ` xmlns:` + fifth + `="urn:test" ` + fifth + `:id="1">` + value + "</" + local + ">"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "GetTransportInfo":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write(BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				decorate("CurrentTransportState", "PLAYING")+
					decorate("CurrentTransportStatus", "OK")+
					decorate("CurrentSpeed", "1")))
		case "GetPositionInfo":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write(BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				decorate("TrackDuration", "00:01:02")+
					decorate("RelTime", "00:00:30")+
					decorate("TrackURI", "http://192.168.1.20:8080/live")))
		case "Insert":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write(BuildSOAPEnvelope(OpenHomePlaylistServiceType, "InsertResponse",
				decorate("NewId", "42")))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	client := NewClient(nil)
	control := server.URL + "/control"
	info, err := client.GetTransportInfo(t.Context(), control)
	if err != nil || info.CurrentTransportState != "PLAYING" || info.CurrentSpeed != "1" {
		t.Fatalf("GetTransportInfo = %+v, %v", info, err)
	}
	position, err := client.GetPositionInfo(t.Context(), control)
	if err != nil || position.TrackDuration.String() != "1m2s" || position.RelTime.String() != "30s" ||
		position.TrackURI != "http://192.168.1.20:8080/live" {
		t.Fatalf("GetPositionInfo = %+v, %v", position, err)
	}
	id, err := client.OpenHomeInsert(t.Context(), control, 0, "http://192.168.1.20:8080/live", "<DIDL-Lite/>")
	if err != nil || id != 42 {
		t.Fatalf("OpenHomeInsert = %d, %v", id, err)
	}
}

// TestWave5Review11FaultDecodesFifthEditionPayload covers finding 5's fault
// path: the UPnP error code must survive a Fifth Edition name in the fault
// payload instead of degrading to an undecodable fault.
func TestWave5Review11FaultDecodesFifthEditionPayload(t *testing.T) {
	fifth := wave5Review11FifthPrefix
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(BuildSOAPEnvelope(avTransportType, "Fault",
			`<faultstring xmlns:`+fifth+`="urn:test" `+fifth+`:id="1">boom</faultstring>`+
				`<detail><UPnPError><errorCode>714</errorCode>`+
				`<errorDescription>Illegal MIME-type</errorDescription></UPnPError></detail>`))
	}))
	defer server.Close()

	_, err := NewClient(nil).GetTransportInfo(t.Context(), server.URL+"/control")
	var fault *SOAPFault
	if !errors.As(err, &fault) || fault.Code != 714 || fault.Description != "Illegal MIME-type" {
		t.Fatalf("fault = %v, want UPnP error 714", err)
	}
}

// TestWave5Review11SOAPStructureNamespaces covers finding 6: Header and Body
// are structural only in the Envelope's namespace, header entries are
// namespace-qualified, and post-Body extensions are namespace-qualified.
func TestWave5Review11SOAPStructureNamespaces(t *testing.T) {
	const envelope = "http://schemas.xmlsoap.org/soap/envelope/"
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "Body in a foreign namespace",
			body: `<s:Envelope xmlns:s="` + envelope + `" xmlns:x="urn:x"><x:Body><Get/></x:Body></s:Envelope>`,
		},
		{
			name: "Body unqualified under a qualified Envelope",
			body: `<s:Envelope xmlns:s="` + envelope + `"><Body><Get/></Body></s:Envelope>`,
		},
		{
			name: "Header in a foreign namespace",
			body: `<s:Envelope xmlns:s="` + envelope + `" xmlns:x="urn:x"><x:Header/><s:Body><Get/></s:Body></s:Envelope>`,
		},
		{
			name: "unqualified header entry",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Header><Auth>ok</Auth></s:Header>` +
				`<s:Body><Get/></s:Body></s:Envelope>`,
		},
		{
			name: "unqualified extension after Body",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Body><Get/></s:Body><Ext/></s:Envelope>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if message, err := decodeSOAP([]byte(tc.body)); err == nil {
				t.Fatalf("invalid SOAP structure accepted: %+v", message)
			}
		})
	}

	// Positive controls: an alternate prefix bound to the envelope namespace is
	// still structural, a qualified header entry and extension are accepted,
	// and an unqualified envelope keeps unqualified structural children.
	for _, valid := range []string{
		`<s:Envelope xmlns:s="` + envelope + `" xmlns:e="` + envelope + `" xmlns:x="urn:x">` +
			`<e:Header><h:Auth xmlns:h="urn:test">ok</h:Auth></e:Header>` +
			`<e:Body><u:Play xmlns:u="urn:u"/></e:Body><x:Extension/></s:Envelope>`,
		`<Envelope><Header><h:Auth xmlns:h="urn:test">ok</h:Auth></Header><Body><Get/></Body></Envelope>`,
	} {
		if _, err := decodeSOAP([]byte(valid)); err != nil {
			t.Fatalf("valid SOAP structure rejected: %v", err)
		}
	}
}

// TestWave5Review11PITargetsAreNCNames covers finding 7: Namespaces in XML 1.0
// makes processing-instruction targets NCNames, so a colon can never appear.
func TestWave5Review11PITargetsAreNCNames(t *testing.T) {
	for _, metadata := range []string{
		`<DIDL-Lite><?a:b data?></DIDL-Lite>`,
		`<DIDL-Lite><?a:b?></DIDL-Lite>`,
		`<DIDL-Lite><item><?x:y z?></item></DIDL-Lite>`,
	} {
		if got := sanitizeCurrentURIMetaData(metadata); got != "" {
			t.Fatalf("colon-containing PI target accepted: %q", metadata)
		}
	}
	if got := sanitizeCurrentURIMetaData(`<DIDL-Lite><?pi data?></DIDL-Lite>`); got == "" {
		t.Fatal("valid processing instruction rejected")
	}
	for _, soap := range []string{
		`<Envelope><Body><Get/></Body><?a:b?></Envelope>`,
		`<Envelope><?a:b?><Body><Get/></Body></Envelope>`,
	} {
		if _, err := decodeSOAP([]byte(soap)); err == nil {
			t.Fatalf("SOAP accepted colon-containing PI target: %q", soap)
		}
	}
}

// TestWave5Review11DeclaredEncodingMustMatchBytes covers finding 7: a declared
// encoding must describe the byte stream the strict reader validated as UTF-8.
func TestWave5Review11DeclaredEncodingMustMatchBytes(t *testing.T) {
	const ascii = `<DIDL-Lite><item><title>plain</title></item></DIDL-Lite>`
	const nonASCII = `<DIDL-Lite><item><title>café</title></item></DIDL-Lite>`
	decl := func(enc string) string {
		return `<?xml version="1.0" encoding="` + enc + `"?>`
	}
	for _, tc := range []struct {
		name   string
		decl   string
		body   string
		accept bool
	}{
		{"UTF-8 with non-ASCII", decl("UTF-8"), nonASCII, true},
		{"lowercase utf-8", decl("utf-8"), nonASCII, true},
		{"utf8 alias", decl("UTF8"), nonASCII, true},
		{"UTF-16 over ASCII bytes", decl("UTF-16"), ascii, false},
		{"UTF-16BE over Non-ASCII bytes", decl("UTF-16BE"), nonASCII, false},
		{"UCS-2 over ASCII bytes", decl("UCS-2"), ascii, false},
		{"ISO-8859-1 over ASCII bytes", decl("ISO-8859-1"), ascii, true},
		{"ISO-8859-1 over UTF-8 bytes", decl("ISO-8859-1"), nonASCII, false},
		{"US-ASCII over ASCII bytes", decl("US-ASCII"), ascii, true},
		{"US-ASCII over non-ASCII bytes", decl("US-ASCII"), nonASCII, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeCurrentURIMetaData(tc.decl + tc.body)
			if tc.accept && got == "" {
				t.Fatalf("valid declared encoding %q rejected", tc.decl)
			}
			if !tc.accept && got != "" {
				t.Fatalf("mismatched declared encoding %q accepted", tc.decl)
			}
		})
	}

	// The same validation guards SOAP envelopes.
	fifthEncoding := `<?xml version="1.0" encoding="UTF-16"?><Envelope><Body><Get/></Body></Envelope>`
	if _, err := decodeSOAP([]byte(fifthEncoding)); err == nil {
		t.Fatal("SOAP accepted a UTF-16 declaration over UTF-8 bytes")
	}
}

// TestWave5Review11AttributeWhitespaceNormalization covers finding 7: literal
// whitespace in attribute values normalizes to a single space before namespace
// resolution, while character references to the same characters are preserved.
func TestWave5Review11AttributeWhitespaceNormalization(t *testing.T) {
	doc, err := parseStrictXML([]byte("<r a=\"1\t2\n3\r4\r\n5\" b=\"x&#x9;y&#10;z&#13;w\" xmlns:p=\"urn:a\tb\"><p:c/></r>"))
	if err != nil {
		t.Fatalf("parseStrictXML: %v", err)
	}
	values := make(map[string]string)
	for _, attr := range doc.Root.Attrs {
		values[attr.Local] = attr.Value
	}
	if got := values["a"]; got != "1 2 3 4 5" {
		t.Fatalf("normalized attribute = %q, want %q", got, "1 2 3 4 5")
	}
	if got := values["b"]; got != "x\ty\nz\rw" {
		t.Fatalf("character references were normalized: %q", got)
	}
	if len(doc.Root.Nodes) != 1 || doc.Root.Nodes[0].Kind != strictXMLNodeElement {
		t.Fatalf("unexpected root content: %+v", doc.Root.Nodes)
	}
	if got := doc.Root.Nodes[0].Element.Name.Space; got != "urn:a b" {
		t.Fatalf("namespace resolved from unnormalized value: %q", got)
	}
}

// TestWave5Review11RawInnerOffsetsShareDocument guards finding 4 at the API
// level: the raw inner content of every element is a byte view of the parsed
// document rather than an independent copy.
func TestWave5Review11RawInnerOffsetsShareDocument(t *testing.T) {
	source := []byte("<r><a><b>text</b></a></r>")
	doc, err := parseStrictXML(source)
	if err != nil {
		t.Fatalf("parseStrictXML: %v", err)
	}
	a := doc.Root.Nodes[0].Element
	b := a.Nodes[0].Element
	if got, want := a.rawInnerXML(), "<b>text</b>"; got != want {
		t.Fatalf("a.rawInnerXML = %q, want %q", got, want)
	}
	if got, want := b.rawInnerXML(), "text"; got != want {
		t.Fatalf("b.rawInnerXML = %q, want %q", got, want)
	}
	// Both views must be subslices of the input buffer.
	if len(a.rawInner) == 0 || &a.rawInner[0] != &source[6] {
		t.Fatal("a.rawInner is not a subslice of the source")
	}
	if len(b.rawInner) == 0 || &b.rawInner[0] != &source[9] {
		t.Fatal("b.rawInner is not a subslice of the source")
	}
}

// TestWave5Review11SOAPArgumentsStayScalar preserves the pre-existing argument
// rules while decoding from the strict tree: duplicates are rejected and
// InstanceID may not nest child elements.
func TestWave5Review11SOAPArgumentsStayScalar(t *testing.T) {
	envelope := func(inner string) []byte {
		return []byte(`<Envelope><Body><Get>` + inner + `</Get></Body></Envelope>`)
	}
	message, err := decodeSOAP(envelope(`<InstanceID><nested>0</nested></InstanceID>`))
	if err != nil {
		t.Fatalf("decodeSOAP: %v", err)
	}
	if _, err := soapArgumentValues(message.Element); err == nil {
		t.Fatal("nested InstanceID accepted")
	}
	message, err = decodeSOAP(envelope(`<A>1</A><A>2</A>`))
	if err != nil {
		t.Fatalf("decodeSOAP: %v", err)
	}
	if _, err := soapArgumentValues(message.Element); err == nil {
		t.Fatal("duplicate SOAP argument accepted")
	}
	message, err = decodeSOAP(envelope(`<A>1</A><B><i>2</i></B>`))
	if err != nil {
		t.Fatalf("decodeSOAP: %v", err)
	}
	args, err := soapArgumentValues(message.Element)
	if err != nil || args["A"] != "1" || args["B"] != "" {
		t.Fatalf("arguments = %+v, %v", args, err)
	}
}
