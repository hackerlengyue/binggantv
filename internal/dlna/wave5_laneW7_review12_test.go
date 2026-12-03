package dlna

// Wave-5 Lane W5-7 Codex review #12 regression coverage for findings 1, 2, 3,
// 6, and 7:
//   1. Only encodings that agree with the validated UTF-8 byte stream are
//      accepted, and a UTF-8 BOM makes an ASCII declaration contradictory.
//   2. A mandatory header entry addressed to this receiver produces a SOAP 1.1
//      MustUnderstand fault before any action is dispatched.
//   3. An OpenHome Id response must contain exactly one scalar Value child
//      before its track ID can authorize a transport command.
//   6. Literal CRLF and CR in character data and CDATA normalize to LF, while
//      character references and raw source offsets stay exact.
//   7. Every non-namespace-declaration attribute on Envelope is qualified.

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWave5Review12DeclaredEncodingPolicy covers finding 1: an encoding name
// is accepted only when it is UTF-8 or an ASCII-compatible legacy encoding over
// pure ASCII bytes, never when unknown or when a UTF-8 BOM contradicts it.
func TestWave5Review12DeclaredEncodingPolicy(t *testing.T) {
	const envelopeBody = `<Envelope><Body><Get/></Body></Envelope>`
	decl := func(enc string) string {
		return `<?xml version="1.0" encoding="` + enc + `"?>`
	}
	for _, tc := range []struct {
		name   string
		body   string
		accept bool
	}{
		{"ASCII SOAP declaring IBM037", decl("IBM037") + envelopeBody, false},
		{"ASCII SOAP declaring windows-1252", decl("windows-1252") + envelopeBody, false},
		{"UTF-8 BOM with US-ASCII declaration", utf8BOM + decl("US-ASCII") + envelopeBody, false},
		{"UTF-8 BOM with ISO-8859-1 declaration", utf8BOM + decl("ISO-8859-1") + envelopeBody, false},
		{"UTF-8 BOM with UTF-8 declaration", utf8BOM + decl("UTF-8") + envelopeBody, true},
		{"UTF-8 BOM without a declaration", utf8BOM + envelopeBody, true},
		{"US-ASCII without a BOM", decl("US-ASCII") + envelopeBody, true},
		{"ASCII alias without a BOM", decl("ASCII") + envelopeBody, true},
		{"LATIN1 alias without a BOM", decl("LATIN1") + envelopeBody, true},
		{"ISO-8859-1 without a BOM", decl("ISO-8859-1") + envelopeBody, true},
		{"UTF-16 is never UTF-8", decl("UTF-16") + envelopeBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSOAP([]byte(tc.body))
			if tc.accept && err != nil {
				t.Fatalf("decodeSOAP rejected valid encoding: %v", err)
			}
			if !tc.accept && err == nil {
				t.Fatal("decodeSOAP accepted an incompatible encoding declaration")
			}
		})
	}

	const didl = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"></DIDL-Lite>`
	if got := sanitizeCurrentURIMetaData(utf8BOM + decl("US-ASCII") + didl); got != "" {
		t.Fatalf("metadata accepted a US-ASCII declaration after a UTF-8 BOM: %q", got)
	}
	if got := sanitizeCurrentURIMetaData(utf8BOM + decl("UTF-8") + didl); got == "" {
		t.Fatal("metadata rejected a UTF-8 declaration after a UTF-8 BOM")
	}
}

// mustUnderstandEnvelope builds a SOAP 1.1 request whose Header carries the
// supplied entry.
func mustUnderstandEnvelope(headerEntry string) string {
	return xml.Header + `<s:Envelope xmlns:s="` + soapNamespace +
		`" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Header>` +
		headerEntry + `</s:Header><s:Body><u:GetTransportInfo xmlns:u="` +
		avTransportType + `"><InstanceID>0</InstanceID></u:GetTransportInfo></s:Body></s:Envelope>`
}

// TestWave5Review12SOAPMustUnderstand covers finding 2 at the envelope layer:
// a mandatory header entry addressed to this node is rejected with a typed
// MustUnderstand error, while non-mandatory or foreign-actor entries and
// invalid mustUnderstand values follow SOAP 1.1 §4.2.3.
func TestWave5Review12SOAPMustUnderstand(t *testing.T) {
	const (
		unknown = `<x:Unknown xmlns:x="urn:review"`
		next    = `http://schemas.xmlsoap.org/soap/actor/next`
	)
	for _, tc := range []struct {
		name    string
		entry   string
		fault   bool
		invalid bool
	}{
		{"mandatory without actor", unknown + ` s:mustUnderstand="1"/>`, true, false},
		{"mandatory actor next", unknown + ` s:actor="` + next + `" s:mustUnderstand="1"/>`, true, false},
		{"mandatory foreign actor", unknown + ` s:actor="urn:other" s:mustUnderstand="1"/>`, false, false},
		{"not mandatory", unknown + ` s:mustUnderstand="0"/>`, false, false},
		{"absent mustUnderstand", unknown + `/>`, false, false},
		{"invalid mustUnderstand value", unknown + ` s:mustUnderstand="2"/>`, true, true},
		{"empty mustUnderstand value", unknown + ` s:mustUnderstand=""/>`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSOAP([]byte(mustUnderstandEnvelope(tc.entry)))
			var mandatory *soapMustUnderstandError
			if tc.fault != errors.As(err, &mandatory) {
				t.Fatalf("decodeSOAP error = %v, want mustUnderstand fault %t", err, tc.fault)
			}
			if err != nil && tc.invalid != strings.Contains(err.Error(), "invalid mustUnderstand") {
				t.Fatalf("decodeSOAP error = %v, invalid-value marker = %t", err, tc.invalid)
			}
		})
	}
}

// wave5Review12PostSOAP posts a raw SOAP request and returns the status and body.
func wave5Review12PostSOAP(t *testing.T, addr, action, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+avTransportPath+"/control", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+avTransportType+"#"+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST SOAP: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read SOAP response: %v", err)
	}
	return resp.StatusCode, string(raw)
}

// TestWave5Review12ReceiverMustUnderstandFault covers finding 2 end to end: the
// receiver answers HTTP 500 with faultcode s:MustUnderstand instead of
// dispatching the action.
func TestWave5Review12ReceiverMustUnderstandFault(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	entry := `<x:Unknown xmlns:x="urn:review" s:mustUnderstand="1"/>`
	status, raw := wave5Review12PostSOAP(t, addr, "GetTransportInfo", mustUnderstandEnvelope(entry))
	if status != http.StatusInternalServerError {
		t.Fatalf("mandatory header status = %d, want 500 (body %s)", status, raw)
	}
	if !strings.Contains(raw, "<faultcode>s:MustUnderstand</faultcode>") {
		t.Fatalf("mandatory header fault = %s, want faultcode s:MustUnderstand", raw)
	}
	if strings.Contains(raw, "<detail>") || strings.Contains(raw, "UPnPError") {
		t.Fatalf("mandatory header fault carried a UPnP detail: %s", raw)
	}

	// A foreign-actor entry is not addressed to this receiver and must not
	// block the action.
	foreign := `<x:Unknown xmlns:x="urn:review" s:actor="urn:other" s:mustUnderstand="1"/>`
	status, raw = wave5Review12PostSOAP(t, addr, "GetTransportInfo", mustUnderstandEnvelope(foreign))
	if status != http.StatusOK || !strings.Contains(raw, "GetTransportInfoResponse") {
		t.Fatalf("foreign-actor header = HTTP %d body %s, want action dispatch", status, raw)
	}
}

// TestWave5Review12OpenHomeDuplicateIDs covers finding 3: duplicate or nested
// Value elements make an OpenHome track ID ambiguous, so ownership checks fail
// closed and no Stop is sent.
func TestWave5Review12OpenHomeDuplicateIDs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   string
		owned   bool
		wantErr bool
	}{
		{"single scalar Value", "<Value>41</Value>", true, false},
		{"duplicate Value elements", "<Value>41</Value><Value>42</Value>", false, true},
		{"nested Value content", "<Value><Inner>41</Inner></Value>", false, true},
		{"missing Value", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
				actions = append(actions, action)
				var reply string
				switch action {
				case "Id":
					reply = tc.reply
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(BuildSOAPEnvelope(OpenHomePlaylistServiceType, action+"Response", reply))
			}))
			defer server.Close()

			client := NewClient(nil)
			device := Device{ID: "uuid:" + t.Name(), OpenHomePlaylistControlURL: server.URL}
			owned, err := client.ownsOpenHomeEntry(t.Context(), server.URL, 41)
			if owned != tc.owned || (err != nil) != tc.wantErr {
				t.Fatalf("ownsOpenHomeEntry = (%t, %v), want (%t, error %t)", owned, err, tc.owned, tc.wantErr)
			}
			actions = nil
			stopErr := client.stopPlayback(t.Context(), device, 41)
			if tc.wantErr {
				if stopErr == nil {
					t.Fatal("stopPlayback succeeded with an ambiguous track ID")
				}
				if len(actions) != 1 || actions[0] != "Id" {
					t.Fatalf("actions = %v, want only the ownership Id query", actions)
				}
				return
			}
			if stopErr != nil {
				t.Fatalf("stopPlayback = %v, want nil", stopErr)
			}
			if len(actions) != 2 || actions[0] != "Id" || actions[1] != "Stop" {
				t.Fatalf("actions = %v, want Id then Stop", actions)
			}
		})
	}
}

// TestWave5Review12LineEndNormalization covers finding 6: literal CRLF and CR
// normalize to LF in character data and CDATA, character references survive,
// and raw inner XML still reports the exact source bytes.
func TestWave5Review12LineEndNormalization(t *testing.T) {
	source := "<r>a\r\nb\rc&#13;d<![CDATA[e\r\nf\rg]]></r>"
	input := []byte(source)
	doc, err := parseStrictXML(input)
	if err != nil {
		t.Fatalf("parseStrictXML: %v", err)
	}
	if got, want := doc.Root.textContent(), "a\nb\nc\rd"+"e\nf\ng"; got != want {
		t.Fatalf("text content = %q, want %q", got, want)
	}
	if got, want := doc.Root.rawInnerXML(), "a\r\nb\rc&#13;d<![CDATA[e\r\nf\rg]]>"; got != want {
		t.Fatalf("raw inner XML = %q, want exact source %q", got, want)
	}
	if len(doc.Root.rawInner) == 0 || &doc.Root.rawInner[0] != &input[3] {
		t.Fatal("raw inner XML is not an exact byte view of the source")
	}

	message, err := decodeSOAP([]byte(`<Envelope><Body><Get><A>x` + "\r\n" + `y` + "\r" + `z&#13;</A></Get></Body></Envelope>`))
	if err != nil {
		t.Fatalf("decodeSOAP: %v", err)
	}
	args, err := soapArgumentValues(message.Element)
	if err != nil {
		t.Fatalf("soapArgumentValues: %v", err)
	}
	if got, want := args["A"], "x\ny\nz\r"; got != want {
		t.Fatalf("SOAP argument = %q, want %q", got, want)
	}
	if !bytes.Contains([]byte(message.Element.rawInnerXML()), []byte("x\r\ny\r")) {
		t.Fatalf("SOAP raw inner XML lost literal line ends: %q", message.Element.rawInnerXML())
	}
}

// TestWave5Review12EnvelopeAttributesQualified covers finding 7: every
// non-namespace-declaration attribute on Envelope must be namespace-qualified.
func TestWave5Review12EnvelopeAttributesQualified(t *testing.T) {
	invalid := `<s:Envelope xmlns:s="` + soapNamespace + `" probe="1"><s:Body><Get/></s:Body></s:Envelope>`
	if _, err := decodeSOAP([]byte(invalid)); err == nil {
		t.Fatal("decodeSOAP accepted an unqualified Envelope attribute")
	}
	valid := `<s:Envelope xmlns:s="` + soapNamespace + `" xmlns:x="urn:probe" x:probe="1"><s:Body><Get/></s:Body></s:Envelope>`
	if _, err := decodeSOAP([]byte(valid)); err != nil {
		t.Fatalf("decodeSOAP rejected a qualified Envelope attribute: %v", err)
	}
	// The xml prefix is a namespace-qualified attribute even without an
	// explicit declaration.
	xmlLang := `<s:Envelope xmlns:s="` + soapNamespace + `" xml:lang="en"><s:Body><Get/></s:Body></s:Envelope>`
	if _, err := decodeSOAP([]byte(xmlLang)); err != nil {
		t.Fatalf("decodeSOAP rejected xml:lang: %v", err)
	}
	// A default namespace declaration stays allowed.
	defaultNS := `<Envelope xmlns="urn:envelope"><Body><Get/></Body></Envelope>`
	if _, err := decodeSOAP([]byte(defaultNS)); err != nil {
		t.Fatalf("decodeSOAP rejected a default namespace declaration: %v", err)
	}
}
