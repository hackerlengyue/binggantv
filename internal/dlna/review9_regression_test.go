package dlna

// Review #9 regression coverage:
//  1. Active SSDP discovery on an interface with both a preferred private
//     address and a usable Auto-IP alias probes from both sources.
//  2. DIDL-Lite validation enforces the XML Namespaces NCName production on
//     element/attribute local names, prefixes, and xmlns declarations.

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

// TestReview9MSearchProbesAutoIPAliasOnMixedInterface proves a mixed
// private+Auto-IP interface sends an M-SEARCH probe set from each usable source,
// while an auxiliary Auto-IP source failure never discards probes already sent
// from the preferred private source.
func TestReview9MSearchProbesAutoIPAliasOnMixedInterface(t *testing.T) {
	const mx = 3
	multicast := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	mixed := ssdpInterface{
		device: net.Interface{Index: 7, Name: "lan0"},
		ip:     [4]byte{192, 168, 1, 10},
		locals: []netip.Prefix{
			netip.MustParsePrefix("192.168.1.10/24"),
			netip.MustParsePrefix("169.254.20.10/16"),
		},
	}

	t.Run("mixed interface probes preferred and Auto-IP sources", func(t *testing.T) {
		var configured [][4]byte
		writes := 0
		sent, err := sendMSearchVia(msearchProbeSet{
			write: func(packet []byte, _ *net.UDPAddr) (int, error) {
				writes++
				return len(packet), nil
			},
			configure: func(ip [4]byte) error {
				configured = append(configured, ip)
				return nil
			},
		}, multicast, mx, []ssdpInterface{mixed})
		if err != nil {
			t.Fatalf("sendMSearchVia: %v", err)
		}
		want := [][4]byte{{192, 168, 1, 10}, {169, 254, 20, 10}}
		if !slices.Equal(configured, want) {
			t.Fatalf("multicast sources = %v, want %v", configured, want)
		}
		if sent != 8 || writes != 8 {
			t.Fatalf("sent=%d writes=%d, want 8 probes (4 packets from 2 sources)", sent, writes)
		}
	})

	t.Run("auxiliary Auto-IP failure keeps preferred probes", func(t *testing.T) {
		writes := 0
		sent, err := sendMSearchVia(msearchProbeSet{
			write: func(packet []byte, _ *net.UDPAddr) (int, error) {
				writes++
				return len(packet), nil
			},
			configure: func(ip [4]byte) error {
				if ip == [4]byte{169, 254, 20, 10} {
					return errors.New("auto-ip alias unavailable")
				}
				return nil
			},
		}, multicast, mx, []ssdpInterface{mixed})
		if err != nil {
			t.Fatalf("auxiliary Auto-IP failure surfaced as a scan error: %v", err)
		}
		if sent != 4 || writes != 4 {
			t.Fatalf("sent=%d writes=%d, want only the 4 preferred probes", sent, writes)
		}
	})

	t.Run("Auto-IP-only interface probes once", func(t *testing.T) {
		autoOnly := ssdpInterface{
			device: net.Interface{Index: 8, Name: "auto0"},
			ip:     [4]byte{169, 254, 20, 10},
			locals: []netip.Prefix{netip.MustParsePrefix("169.254.20.10/16")},
		}
		if got, want := msearchProbeSources(autoOnly), [][4]byte{{169, 254, 20, 10}}; !slices.Equal(got, want) {
			t.Fatalf("Auto-IP-only sources = %v, want %v", got, want)
		}
	})

	t.Run("duplicate and non-Auto-IP aliases are not re-probed", func(t *testing.T) {
		iface := ssdpInterface{
			ip: [4]byte{192, 168, 1, 10},
			locals: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.10/24"),
				netip.MustParsePrefix("169.254.20.10/16"),
				netip.MustParsePrefix("169.254.20.10/16"),
				netip.MustParsePrefix("10.9.9.9/8"),
			},
		}
		want := [][4]byte{{192, 168, 1, 10}, {169, 254, 20, 10}}
		if got := msearchProbeSources(iface); !slices.Equal(got, want) {
			t.Fatalf("sources = %v, want %v", got, want)
		}
	})

	t.Run("unicast target needs no interface sources", func(t *testing.T) {
		writes := 0
		sent, err := sendMSearchVia(msearchProbeSet{
			write: func(packet []byte, _ *net.UDPAddr) (int, error) {
				writes++
				return len(packet), nil
			},
			configure: func([4]byte) error {
				t.Fatal("unicast probe configured a multicast interface")
				return nil
			},
		}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1900}, mx, []ssdpInterface{mixed})
		if err != nil || sent != 4 || writes != 4 {
			t.Fatalf("unicast send sent=%d writes=%d err=%v, want 4 probes without configuration", sent, writes, err)
		}
	})
}

// TestReview9DIDLNCNameValidation covers the XML Namespaces 1.0 NCName
// production for element local names, element prefixes, attribute local names,
// attribute prefixes, and xmlns:<prefix> declarations, plus positive controls
// for ASCII and non-ASCII NCNames.
func TestReview9DIDLNCNameValidation(t *testing.T) {
	const didlOpen = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"`
	const stream = "http://192.168.1.20:8080/live"

	for _, tc := range []struct {
		name     string
		metadata string
		valid    bool
	}{
		{"element local starts with digit", didlOpen + ` xmlns:p="urn:example"><p:1item><title>Bad</title></p:1item></DIDL-Lite>`, false},
		{"element local starts with hyphen", didlOpen + ` xmlns:p="urn:example"><p:-id><title>Bad</title></p:-id></DIDL-Lite>`, false},
		{"element local starts with dot", didlOpen + ` xmlns:p="urn:example"><p:.id/></DIDL-Lite>`, false},
		{"element prefix starts with digit", didlOpen + ` xmlns:1p="urn:example"><1p:item/></DIDL-Lite>`, false},
		{"element prefix starts with hyphen", didlOpen + ` xmlns:-p="urn:example"><-p:item/></DIDL-Lite>`, false},
		{"xmlns prefix starts with digit", didlOpen + ` xmlns:1p="urn:example"><item/></DIDL-Lite>`, false},
		{"xmlns prefix starts with hyphen", didlOpen + ` xmlns:-p="urn:example"><item/></DIDL-Lite>`, false},
		{"attribute local starts with hyphen", didlOpen + ` xmlns:p="urn:example"><item p:-attr="1"/></DIDL-Lite>`, false},
		{"attribute local starts with digit", didlOpen + ` xmlns:p="urn:example"><item p:1attr="1"/></DIDL-Lite>`, false},
		{"attribute prefix starts with digit", didlOpen + ` xmlns:1p="urn:example"><item 1p:id="1"/></DIDL-Lite>`, false},
		{"attribute prefix starts with hyphen", didlOpen + ` xmlns:-p="urn:example"><item -p:id="1"/></DIDL-Lite>`, false},
		{"valid dc title", didlOpen + ` xmlns:dc="http://purl.org/dc/elements/1.1/"><item><dc:title>Good</dc:title></item></DIDL-Lite>`, true},
		{"valid upnp class name chars", didlOpen + ` xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item><upnp:class>object.item.videoItem</upnp:class></item></DIDL-Lite>`, true},
		{"valid underscore and mid-name punctuation", didlOpen + `><item _id="1"><a-b.c1/></item></DIDL-Lite>`, true},
		{"valid unicode prefix", didlOpen + ` xmlns:é="urn:example"><é:item><title>Good</title></é:item></DIDL-Lite>`, true},
		{"valid unicode local", didlOpen + `><item><é_item/></item></DIDL-Lite>`, true},
		{"valid xml built-in attribute prefix", didlOpen + `><item xml:lang="en"><title>Good</title></item></DIDL-Lite>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sanitized := sanitizeCurrentURIMetaData(tc.metadata)
			if tc.valid {
				if sanitized == "" {
					t.Fatalf("valid DIDL was rejected: %s", tc.metadata)
				}
				run := &receiverRun{}
				if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
					"CurrentURI":         stream,
					"CurrentURIMetaData": tc.metadata,
				}); fault != nil {
					t.Fatalf("SetAVTransportURI fault: %+v", fault)
				}
				if run.uriMetaData != tc.metadata {
					t.Fatalf("valid DIDL stored as %q", run.uriMetaData)
				}
				return
			}
			if sanitized != "" {
				t.Fatalf("sanitizeCurrentURIMetaData accepted invalid NCName: %q", sanitized)
			}
			run := &receiverRun{}
			if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
				"CurrentURI":         stream,
				"CurrentURIMetaData": tc.metadata,
			}); fault != nil {
				t.Fatalf("SetAVTransportURI fault: %+v", fault)
			}
			if run.uriMetaData != "" || run.media.Title != "" {
				t.Fatalf("invalid DIDL stored as %q with title %q", run.uriMetaData, run.media.Title)
			}
		})
	}
}

// TestReview9XMLNCNameProduction exercises the NCName predicate directly,
// including the NameStartChar/NameChar boundaries.
func TestReview9XMLNCNameProduction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		valid bool
	}{
		{"letter", "a", true},
		{"underscore", "_", true},
		{"letters digits hyphen dot", "a-b.c1", true},
		{"middle dot after start", "a·b", true},
		{"combining mark after start", "à", true},
		{"connector punctuation after start", "a‿", true},
		{"latin-1 start", "é", true},
		{"cjk start", "字", true},
		{"empty", "", false},
		{"leading digit", "1a", false},
		{"leading hyphen", "-a", false},
		{"leading dot", ".a", false},
		{"leading middle dot", "·a", false},
		{"leading combining mark", "̀a", false},
		{"colon", "a:b", false},
		{"space", "a b", false},
		{"xmlns prefix name", "xmlns", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isXMLNCName(tc.value); got != tc.valid {
				t.Fatalf("isXMLNCName(%q) = %v, want %v", tc.value, got, tc.valid)
			}
		})
	}
}
