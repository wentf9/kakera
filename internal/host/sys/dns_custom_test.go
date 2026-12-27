package sys_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	testDNSHeaderSize       = 12
	testDNSOffFlags         = 2
	testDNSOffQDCount       = 4
	testDNSOffANCount       = 6
	testDNSOffNSCount       = 8
	testDNSOffARCount       = 10
	testDNSQuestionQNameOff = 12

	testDNSFlagsRespNOERROR uint16 = 0x8180
	testDNSRCodeSERVFAIL    uint16 = 2
	testDNSRCodeNXDOMAIN    uint16 = 3

	testDNSTypeA     uint16 = 1
	testDNSTypeCNAME uint16 = 5
	testDNSTypeAAAA  uint16 = 28
	testDNSClassIN   uint16 = 1
)

func appendDNSCompressionPtr(dst []byte, offset int) []byte {
	return append(dst, byte(0xC0|((offset>>8)&0x3F)), byte(offset&0xFF))
}

func initTestDNSResponse(query []byte, anCount uint16) []byte {
	resp := slices.Clone(query)
	binary.BigEndian.PutUint16(resp[testDNSOffFlags:testDNSOffFlags+2], testDNSFlagsRespNOERROR)
	binary.BigEndian.PutUint16(resp[testDNSOffANCount:testDNSOffANCount+2], anCount)
	return resp
}

func TestIPPreference_ParseAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero sys.IPPreference
	if zero.IsValid() {
		t.Fatal("zero IPPreference must be invalid (fail-closed)")
	}
	if zero.String() != "invalid" {
		t.Fatalf("zero.String() = %q, want invalid", zero.String())
	}

	all := sys.AllIPPreferences()
	if len(all) != 5 {
		t.Fatalf("len(AllIPPreferences()) = %d, want 5", len(all))
	}
	for _, pref := range all {
		if !pref.IsValid() {
			t.Fatalf("AllIPPreferences contains invalid value %v", pref)
		}
		parsed, err := sys.ParseIPPreference(pref.String())
		if err != nil || parsed != pref {
			t.Fatalf("ParseIPPreference(%q) = (%v, %v), want (%v, nil)", pref.String(), parsed, err, pref)
		}
	}

	aliases := map[string]sys.IPPreference{
		" AUTO ":     sys.IPPreferenceAuto,
		"ipv4-first": sys.IPPreferenceIPv4First,
		"IPv6-First": sys.IPPreferenceIPv6First,
		"ipv4-only":  sys.IPPreferenceIPv4Only,
		"ipv6-only":  sys.IPPreferenceIPv6Only,
	}
	for raw, want := range aliases {
		got, err := sys.ParseIPPreference(raw)
		if err != nil || got != want {
			t.Fatalf("ParseIPPreference(%q) = (%v, %v), want (%v, nil)", raw, got, err, want)
		}
	}

	for _, bad := range []string{"", "   ", "ipv5", "dual", "https://user:s3cr3t@example.com"} {
		got, err := sys.ParseIPPreference(bad)
		if !errors.Is(err, ports.ErrInvalidArgument) || got.IsValid() {
			t.Fatalf("ParseIPPreference(%q) = (%v, %v), want (invalid, ErrInvalidArgument)", bad, got, err)
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("ParseIPPreference error leaked secret: %v", err)
		}
	}
}

func TestOrderAndFilterAddrs_AllModes(t *testing.T) {
	defer goleak.VerifyNone(t)

	v6a := netip.MustParseAddr("2001:db8::1")
	v4a := netip.MustParseAddr("192.0.2.10")
	v6b := netip.MustParseAddr("2001:db8::2")
	v4b := netip.MustParseAddr("192.0.2.20")
	v4Mapped := netip.MustParseAddr("::ffff:192.0.2.10")
	mixed := []netip.Addr{v6a, v4a, v6b, v4Mapped, v4b, {}}

	cases := []struct {
		pref sys.IPPreference
		want []netip.Addr
	}{
		{sys.IPPreferenceAuto, []netip.Addr{v6a, v4a, v6b, v4b}},
		{sys.IPPreferenceIPv4First, []netip.Addr{v4a, v4b, v6a, v6b}},
		{sys.IPPreferenceIPv6First, []netip.Addr{v6a, v6b, v4a, v4b}},
		{sys.IPPreferenceIPv4Only, []netip.Addr{v4a, v4b}},
		{sys.IPPreferenceIPv6Only, []netip.Addr{v6a, v6b}},
	}
	for _, tc := range cases {
		got, err := sys.OrderAndFilterAddrs(mixed, tc.pref)
		if err != nil {
			t.Fatalf("OrderAndFilterAddrs(%s): %v", tc.pref, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("OrderAndFilterAddrs(%s) = %v, want %v", tc.pref, got, tc.want)
		}
	}

	if _, err := sys.OrderAndFilterAddrs([]netip.Addr{v4a}, sys.IPPreferenceIPv6Only); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("ipv6_only on v4-only = %v, want ErrNoMatchingIPAddress", err)
	}
	if _, err := sys.OrderAndFilterAddrs([]netip.Addr{v6a}, sys.IPPreferenceIPv4Only); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("ipv4_only on v6-only = %v, want ErrNoMatchingIPAddress", err)
	}
	if _, err := sys.OrderAndFilterAddrs(nil, sys.IPPreferenceAuto); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("empty addrs = %v, want ErrNoMatchingIPAddress", err)
	}
	if _, err := sys.OrderAndFilterAddrs(mixed, sys.IPPreferenceInvalid); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("invalid pref = %v, want ErrInvalidArgument", err)
	}
}

func TestCustomDNSResolver_ConfigAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero *sys.CustomDNSResolver
	if zero.IsValid() || zero.Preference().IsValid() {
		t.Fatal("nil CustomDNSResolver must be invalid")
	}
	if _, err := zero.LookupIPAddr(context.Background(), "example.com"); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("nil LookupIPAddr = %v, want ErrInvalidDNSResolver", err)
	}

	badConfigs := []struct {
		name string
		cfg  sys.CustomDNSConfig
	}{
		{"invalid_pref", sys.CustomDNSConfig{Preference: sys.IPPreference(99)}},
		{"negative_timeout", sys.CustomDNSConfig{Timeout: -time.Second}},
		{"empty_server", sys.CustomDNSConfig{Servers: []string{""}}},
		{"url_in_servers", sys.CustomDNSConfig{Servers: []string{"https://1.1.1.1"}}},
		{"bad_server_port_zero", sys.CustomDNSConfig{Servers: []string{"1.1.1.1:0"}}},
		{"bad_server_port_high", sys.CustomDNSConfig{Servers: []string{"1.1.1.1:70000"}}},
		{"bad_server_crlf", sys.CustomDNSConfig{Servers: []string{"1.1.1.1\r\n"}}},
		{"http_doh_disallowed", sys.CustomDNSConfig{DoHURL: "http://127.0.0.1:8080/dns-query"}},
		{"http_doh_nonloopback_even_with_flag", sys.CustomDNSConfig{DoHURL: "http://example.com/dns-query", AllowInsecureLoopback: true}},
		{"ftp_doh", sys.CustomDNSConfig{DoHURL: "ftp://dns.example.com/dns-query"}},
		{"doh_missing_host", sys.CustomDNSConfig{DoHURL: "https:///dns-query"}},
		{"doh_bad_port", sys.CustomDNSConfig{DoHURL: "https://dns.example.com:99999/dns-query"}},
		{"doh_with_secret_bad_scheme", sys.CustomDNSConfig{DoHURL: "http://alice:supersecretpw@dns.example.com/dns-query?token=tok123"}},
	}
	for _, tc := range badConfigs {
		res, err := sys.NewCustomDNSResolver(tc.cfg)
		if !errors.Is(err, sys.ErrInvalidDNSConfig) || res != nil {
			t.Fatalf("case %s: NewCustomDNSResolver = (%v, %v), want (nil, ErrInvalidDNSConfig)", tc.name, res, err)
		}
		if strings.Contains(err.Error(), "supersecretpw") || strings.Contains(err.Error(), "tok123") {
			t.Fatalf("case %s: error leaked credentials: %v", tc.name, err)
		}
	}

	validRes, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		Servers: []string{"8.8.8.8", "2001:4860:4860::8888", "[2001:4860:4860::8844]", "dns.google"},
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver valid servers: %v", err)
	}
	defer func() { _ = validRes.Close() }()
	if !validRes.IsValid() || validRes.Preference() != sys.IPPreferenceAuto {
		t.Fatalf("validRes invalid or wrong default pref: valid=%v pref=%v", validRes.IsValid(), validRes.Preference())
	}

	var nilCtx context.Context
	if _, err := validRes.LookupIPAddr(nilCtx, "example.com"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(nilCtx) = %v, want ErrInvalidArgument", err)
	}
	if _, err := validRes.LookupIPAddr(context.Background(), ""); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(empty) = %v, want ErrInvalidArgument", err)
	}
	if _, err := validRes.LookupIPAddr(context.Background(), "host\r\nbad"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("LookupIPAddr(CRLF) = %v, want ErrInvalidArgument", err)
	}
}

func TestCustomDNSResolver_CustomUDPServer_AllPreferences(t *testing.T) {
	defer goleak.VerifyNone(t)

	v4 := netip.MustParseAddr("198.51.100.42")
	v6 := netip.MustParseAddr("2001:db8::42")

	runWithMockUDPDNS(t, func(query []byte) ([]byte, bool) {
		name, qtype, ok := parseTestDNSQuery(query)
		if !ok || name != "dual.example.test" {
			return buildTestDNSHeaderOnly(query, testDNSRCodeNXDOMAIN), true
		}
		switch qtype {
		case testDNSTypeA:
			return buildTestDNSAddrResponse(query, []netip.Addr{v4}), true
		case testDNSTypeAAAA:
			return buildTestDNSAddrResponse(query, []netip.Addr{v6}), true
		default:
			return buildTestDNSAddrResponse(query, nil), true
		}
	}, func(ctx context.Context, srvAddr string) {
		cases := []struct {
			pref sys.IPPreference
			want []netip.Addr
		}{
			{sys.IPPreferenceIPv4First, []netip.Addr{v4, v6}},
			{sys.IPPreferenceIPv6First, []netip.Addr{v6, v4}},
			{sys.IPPreferenceIPv4Only, []netip.Addr{v4}},
			{sys.IPPreferenceIPv6Only, []netip.Addr{v6}},
		}
		for _, tc := range cases {
			res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
				Servers:    []string{srvAddr},
				Preference: tc.pref,
				Timeout:    2 * time.Second,
			})
			if err != nil {
				t.Fatalf("NewCustomDNSResolver(%s): %v", tc.pref, err)
			}
			got, err := res.LookupIPAddr(ctx, "dual.example.test")
			if err != nil {
				t.Fatalf("LookupIPAddr(%s): %v", tc.pref, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("LookupIPAddr(%s) = %v, want %v", tc.pref, got, tc.want)
			}
			_ = res.Close()
		}

		autoRes, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
			Servers:    []string{srvAddr},
			Preference: sys.IPPreferenceAuto,
			Timeout:    2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewCustomDNSResolver(auto): %v", err)
		}
		got, err := autoRes.LookupIPAddr(ctx, "dual.example.test")
		if err != nil {
			t.Fatalf("LookupIPAddr(auto): %v", err)
		}
		if len(got) != 2 || !slices.Contains(got, v4) || !slices.Contains(got, v6) {
			t.Fatalf("LookupIPAddr(auto) = %v, want both %v and %v", got, v4, v6)
		}
		_ = autoRes.Close()
	})
}

func TestCustomDNSResolver_CustomUDPServer_Failover(t *testing.T) {
	defer goleak.VerifyNone(t)

	var primaryHits atomic.Int32
	var secondaryHits atomic.Int32
	wantIP := netip.MustParseAddr("203.0.113.7")

	runWithMockUDPDNS(t, func(query []byte) ([]byte, bool) {
		primaryHits.Add(1)
		return buildTestDNSHeaderOnly(query, testDNSRCodeSERVFAIL), true
	}, func(ctx context.Context, primaryAddr string) {
		runWithMockUDPDNS(t, func(query []byte) ([]byte, bool) {
			secondaryHits.Add(1)
			_, qtype, ok := parseTestDNSQuery(query)
			if !ok {
				return nil, false
			}
			if qtype == testDNSTypeA {
				return buildTestDNSAddrResponse(query, []netip.Addr{wantIP}), true
			}
			return buildTestDNSAddrResponse(query, nil), true
		}, func(ctx2 context.Context, secondaryAddr string) {
			res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
				Servers:    []string{primaryAddr, secondaryAddr},
				Preference: sys.IPPreferenceIPv4Only,
				Timeout:    time.Second,
			})
			if err != nil {
				t.Fatalf("NewCustomDNSResolver: %v", err)
			}
			defer func() { _ = res.Close() }()

			got, err := res.LookupIPAddr(ctx2, "failover.example.test")
			if err != nil {
				t.Fatalf("LookupIPAddr failover failed: %v", err)
			}
			if !slices.Equal(got, []netip.Addr{wantIP}) {
				t.Fatalf("LookupIPAddr failover = %v, want [%v]", got, wantIP)
			}
			if primaryHits.Load() == 0 || secondaryHits.Load() == 0 {
				t.Fatalf("expected both primary (%d) and secondary (%d) servers to be queried", primaryHits.Load(), secondaryHits.Load())
			}
		})
	})
}

func TestCustomDNSResolver_DoH_TLS_DualStackAndPreferences(t *testing.T) {
	defer goleak.VerifyNone(t)

	v4 := netip.MustParseAddr("93.184.216.34")
	v6 := netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")
	var aQueries, aaaaQueries atomic.Int32

	srv := httptest.NewTLSServer(newDualStackDoHHandler(v4, v6, &aQueries, &aaaaQueries))
	defer srv.Close()

	cases := []struct {
		pref sys.IPPreference
		host string
		want []netip.Addr
	}{
		{sys.IPPreferenceAuto, "dual.example.test", []netip.Addr{v4, v6}},
		{sys.IPPreferenceIPv4First, "dual.example.test", []netip.Addr{v4, v6}},
		{sys.IPPreferenceIPv6First, "dual.example.test", []netip.Addr{v6, v4}},
		{sys.IPPreferenceIPv4Only, "dual.example.test", []netip.Addr{v4}},
		{sys.IPPreferenceIPv6Only, "dual.example.test", []netip.Addr{v6}},
		{sys.IPPreferenceIPv6First, "v4only.example.test", []netip.Addr{v4}},
	}
	for _, tc := range cases {
		res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
			DoHURL:     srv.URL + "/dns-query",
			Preference: tc.pref,
			Timeout:    2 * time.Second,
			Transport:  srv.Client().Transport,
		})
		if err != nil {
			t.Fatalf("NewCustomDNSResolver(%s): %v", tc.pref, err)
		}
		got, err := res.LookupIPAddr(context.Background(), tc.host)
		if err != nil {
			t.Fatalf("LookupIPAddr(%s, %s): %v", tc.pref, tc.host, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("LookupIPAddr(%s, %s) = %v, want %v", tc.pref, tc.host, got, tc.want)
		}
		_ = res.Close()
	}

	v6OnlyRes, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:     srv.URL + "/dns-query",
		Preference: sys.IPPreferenceIPv6Only,
		Timeout:    2 * time.Second,
		Transport:  srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver(ipv6_only): %v", err)
	}
	if _, err := v6OnlyRes.LookupIPAddr(context.Background(), "v4only.example.test"); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("ipv6_only on v4only = %v, want ErrNoMatchingIPAddress", err)
	}
	if aQueries.Load() == 0 || aaaaQueries.Load() == 0 {
		t.Fatalf("expected both A (%d) and AAAA (%d) DoH queries", aQueries.Load(), aaaaQueries.Load())
	}
}

func TestCustomDNSResolver_DoH_AllowInsecureLoopback(t *testing.T) {
	defer goleak.VerifyNone(t)

	v4 := netip.MustParseAddr("93.184.216.34")
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, qtype, _ := parseTestDNSQuery(body)
		w.Header().Set("Content-Type", "application/dns-message")
		if qtype == testDNSTypeA {
			_, _ = w.Write(buildTestDNSAddrResponse(body, []netip.Addr{v4}))
			return
		}
		_, _ = w.Write(buildTestDNSAddrResponse(body, nil))
	}))
	defer plainSrv.Close()

	plainRes, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:                plainSrv.URL + "/dns-query",
		AllowInsecureLoopback: true,
		Preference:            sys.IPPreferenceIPv4Only,
		Timeout:               2 * time.Second,
		Transport:             plainSrv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver(AllowInsecureLoopback): %v", err)
	}
	gotPlain, err := plainRes.LookupIPAddr(context.Background(), "plain.example.test")
	if err != nil || !slices.Equal(gotPlain, []netip.Addr{v4}) {
		t.Fatalf("plain loopback DoH = (%v, %v), want ([%v], nil)", gotPlain, err, v4)
	}
}

func newDualStackDoHHandler(v4, v6 netip.Addr, aQueries, aaaaQueries *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Content-Type") != "application/dns-message" || r.Header.Get("Accept") != "application/dns-message" {
			http.Error(w, "bad headers", http.StatusUnsupportedMediaType)
			return
		}
		reqBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		name, qtype, ok := parseTestDNSQuery(reqBody)
		if !ok {
			http.Error(w, "bad wire query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		switch {
		case name == "dual.example.test" && qtype == testDNSTypeA:
			aQueries.Add(1)
			_, _ = w.Write(buildTestDNSAddrResponse(reqBody, []netip.Addr{v4}))
		case name == "dual.example.test" && qtype == testDNSTypeAAAA:
			aaaaQueries.Add(1)
			_, _ = w.Write(buildTestDNSAddrResponse(reqBody, []netip.Addr{v6}))
		case name == "v4only.example.test" && qtype == testDNSTypeA:
			_, _ = w.Write(buildTestDNSAddrResponse(reqBody, []netip.Addr{v4}))
		case name == "v4only.example.test" && qtype == testDNSTypeAAAA:
			_, _ = w.Write(buildTestDNSAddrResponse(reqBody, nil))
		default:
			_, _ = w.Write(buildTestDNSHeaderOnly(reqBody, testDNSRCodeNXDOMAIN))
		}
	})
}

func TestCustomDNSResolver_DoH_CNAMEPointerDecompression(t *testing.T) {
	defer goleak.VerifyNone(t)

	wantIP := netip.MustParseAddr("198.51.100.99")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		_, qtype, ok := parseTestDNSQuery(reqBody)
		if !ok {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		if qtype != testDNSTypeA {
			_, _ = w.Write(buildTestDNSAddrResponse(reqBody, nil))
			return
		}
		resp := initTestDNSResponse(reqBody, 2)
		const exampleSuffixOff = testDNSQuestionQNameOff + 4
		cnameTarget := appendDNSCompressionPtr([]byte{3, 'c', 'd', 'n'}, exampleSuffixOff)
		resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
		resp = binary.BigEndian.AppendUint16(resp, testDNSTypeCNAME)
		resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
		resp = binary.BigEndian.AppendUint32(resp, 60)
		resp = binary.BigEndian.AppendUint16(resp, uint16(len(cnameTarget)))
		cnameRDataOffset := len(resp)
		resp = append(resp, cnameTarget...)

		resp = appendDNSCompressionPtr(resp, cnameRDataOffset)
		resp = binary.BigEndian.AppendUint16(resp, testDNSTypeA)
		resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
		resp = binary.BigEndian.AppendUint32(resp, 60)
		resp = binary.BigEndian.AppendUint16(resp, 4)
		b4 := wantIP.As4()
		resp = append(resp, b4[:]...)

		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:     srv.URL + "/dns-query",
		Preference: sys.IPPreferenceIPv4First,
		Timeout:    2 * time.Second,
		Transport:  srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver: %v", err)
	}
	defer func() { _ = res.Close() }()

	got, err := res.LookupIPAddr(context.Background(), "www.example.test")
	if err != nil {
		t.Fatalf("LookupIPAddr(CNAME compressed): %v", err)
	}
	if !slices.Equal(got, []netip.Addr{wantIP}) {
		t.Fatalf("LookupIPAddr(CNAME compressed) = %v, want [%v]", got, wantIP)
	}
}

func TestCustomDNSResolver_DoH_CompressionLoopAndMalformedRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name    string
		build   func(query []byte) (status int, body []byte)
		wantErr error
	}{
		{
			name: "self_pointer_loop_in_answer_owner",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 1)
				loopOff := len(resp)
				resp = appendDNSCompressionPtr(resp, loopOff)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeA)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, 4)
				resp = append(resp, 1, 2, 3, 4)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "two_hop_pointer_loop_in_cname_target",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 1)
				resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeCNAME)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, 4)
				offA := len(resp)
				offB := offA + 2
				resp = appendDNSCompressionPtr(resp, offB)
				resp = appendDNSCompressionPtr(resp, offA)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "pointer_into_dns_header",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 1)
				resp = appendDNSCompressionPtr(resp, testDNSOffFlags)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeA)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, 4)
				resp = append(resp, 1, 2, 3, 4)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "pointer_out_of_bounds",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 1)
				resp = append(resp, 0xFF, 0xFF)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "cname_semantic_loop",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 2)
				target1 := []byte{4, 'l', 'o', 'o', 'p', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 4, 't', 'e', 's', 't', 0}
				resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeCNAME)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, uint16(len(target1)))
				t1Off := len(resp)
				resp = append(resp, target1...)
				resp = appendDNSCompressionPtr(resp, t1Off)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeCNAME)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, 2)
				resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "truncated_packet",
			build: func(_ []byte) (int, []byte) {
				return http.StatusOK, []byte{0, 1, 2, 3}
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "bad_a_rdlength",
			build: func(query []byte) (int, []byte) {
				resp := initTestDNSResponse(query, 1)
				resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
				resp = binary.BigEndian.AppendUint16(resp, testDNSTypeA)
				resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
				resp = binary.BigEndian.AppendUint32(resp, 60)
				resp = binary.BigEndian.AppendUint16(resp, 3)
				resp = append(resp, 1, 2, 3)
				return http.StatusOK, resp
			},
			wantErr: sys.ErrMalformedDNSMessage,
		},
		{
			name: "http_500_error",
			build: func(_ []byte) (int, []byte) {
				return http.StatusInternalServerError, []byte("boom")
			},
			wantErr: sys.ErrDoHQueryFailed,
		},
		{
			name: "nxdomain_rcode",
			build: func(query []byte) (int, []byte) {
				return http.StatusOK, buildTestDNSHeaderOnly(query, testDNSRCodeNXDOMAIN)
			},
			wantErr: sys.ErrDoHQueryFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqBody, _ := io.ReadAll(r.Body)
				status, body := tc.build(reqBody)
				w.Header().Set("Content-Type", "application/dns-message")
				w.WriteHeader(status)
				_, _ = w.Write(body)
			}))
			defer func() {
				srv.Client().CloseIdleConnections()
				srv.Close()
			}()

			res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
				DoHURL:     srv.URL + "/dns-query?token=supersecret",
				Preference: sys.IPPreferenceAuto,
				Timeout:    2 * time.Second,
				Transport:  srv.Client().Transport,
			})
			if err != nil {
				t.Fatalf("NewCustomDNSResolver: %v", err)
			}
			defer func() { _ = res.Close() }()

			_, err = res.LookupIPAddr(context.Background(), "bad.example.test")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("LookupIPAddr = %v, want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("DoH error leaked secret token: %v", err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCustomDNSResolver_DoH_RejectsRedirectsFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var plainHits atomic.Int32
	plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plainTarget.Close()

	var tlsHits atomic.Int32
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tlsHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsTarget.Close()

	cases := []struct {
		name            string
		status          int
		location        string
		wantSubstring   string
		forbiddenSecret string
	}{
		{
			name:            "https_to_http_downgrade_307",
			status:          http.StatusTemporaryRedirect,
			location:        plainTarget.URL + "/dns-query?token=redir-secret-999",
			wantSubstring:   "downgrade",
			forbiddenSecret: "redir-secret-999",
		},
		{
			name:            "https_to_http_downgrade_308",
			status:          http.StatusPermanentRedirect,
			location:        plainTarget.URL + "/dns-query?passkey=pk-secret-888",
			wantSubstring:   "downgrade",
			forbiddenSecret: "pk-secret-888",
		},
		{
			name:            "https_to_https_redirect_blocked",
			status:          http.StatusTemporaryRedirect,
			location:        tlsTarget.URL + "/dns-query?token=tls-redir-secret",
			wantSubstring:   "redirects are not allowed",
			forbiddenSecret: "tls-redir-secret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redirectSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", tc.location)
				w.WriteHeader(tc.status)
			}))
			defer func() {
				redirectSrv.Client().CloseIdleConnections()
				redirectSrv.Close()
			}()

			res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
				DoHURL:     redirectSrv.URL + "/dns-query",
				Preference: sys.IPPreferenceIPv4Only,
				Timeout:    2 * time.Second,
				Transport:  redirectSrv.Client().Transport,
			})
			if err != nil {
				t.Fatalf("NewCustomDNSResolver: %v", err)
			}
			defer func() { _ = res.Close() }()

			_, err = res.LookupIPAddr(context.Background(), "redirect.example.test")
			if !errors.Is(err, sys.ErrDoHQueryFailed) {
				t.Fatalf("LookupIPAddr = %v, want ErrDoHQueryFailed", err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstring) {
				t.Fatalf("LookupIPAddr error %q missing expected %q", err.Error(), tc.wantSubstring)
			}
			if strings.Contains(err.Error(), tc.forbiddenSecret) {
				t.Fatalf("LookupIPAddr redirect error leaked secret %q: %v", tc.forbiddenSecret, err)
			}
		})
	}

	if got := plainHits.Load(); got != 0 {
		t.Fatalf("plaintext redirect target received %d hits, want 0", got)
	}
	if got := tlsHits.Load(); got != 0 {
		t.Fatalf("HTTPS redirect target received %d hits, want 0", got)
	}
}

func TestCustomDNSResolver_DoH_LargeANCOUNTBoundedAlloc(t *testing.T) {
	defer goleak.VerifyNone(t)

	crafted := make([]byte, testDNSHeaderSize)
	binary.BigEndian.PutUint16(crafted[testDNSOffFlags:testDNSOffFlags+2], testDNSFlagsRespNOERROR)
	binary.BigEndian.PutUint16(crafted[testDNSOffQDCount:testDNSOffQDCount+2], 0)
	binary.BigEndian.PutUint16(crafted[testDNSOffANCount:testDNSOffANCount+2], 65535)

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/dns-message"}},
			Body:       io.NopCloser(bytes.NewReader(crafted)),
			Request:    req,
		}, nil
	})

	res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:     "https://doh.example.test/dns-query",
		Preference: sys.IPPreferenceIPv4Only,
		Timeout:    2 * time.Second,
		Transport:  rt,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver: %v", err)
	}
	defer func() { _ = res.Close() }()

	if _, err := res.LookupIPAddr(context.Background(), "ancount.example.test"); !errors.Is(err, sys.ErrMalformedDNSMessage) {
		t.Fatalf("LookupIPAddr(ANCOUNT=65535) = %v, want ErrMalformedDNSMessage", err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const iterations = 20
	for range iterations {
		if _, err := res.LookupIPAddr(context.Background(), "ancount.example.test"); !errors.Is(err, sys.ErrMalformedDNSMessage) {
			t.Fatalf("LookupIPAddr(ANCOUNT=65535) = %v, want ErrMalformedDNSMessage", err)
		}
	}
	runtime.ReadMemStats(&after)

	const maxExpectedBytes = 4 << 20
	if delta := after.TotalAlloc - before.TotalAlloc; delta > maxExpectedBytes {
		t.Fatalf("20 lookups with ANCOUNT=65535 allocated %d bytes (> %d); ANCOUNT slice preallocation must be capped", delta, maxExpectedBytes)
	}
}

func TestCustomDNSResolver_ContextCancellationAndIPLiterals(t *testing.T) {
	defer goleak.VerifyNone(t)

	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	res, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:     srv.URL + "/dns-query",
		Preference: sys.IPPreferenceAuto,
		Timeout:    5 * time.Second,
		Transport:  srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver: %v", err)
	}
	defer func() { _ = res.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = res.LookupIPAddr(ctx, "stalled.example.test")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled DoH lookup = %v, want context.DeadlineExceeded", err)
	}

	v6Only, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		DoHURL:     srv.URL + "/dns-query",
		Preference: sys.IPPreferenceIPv6Only,
		Transport:  srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver(v6only): %v", err)
	}
	gotV6, err := v6Only.LookupIPAddr(context.Background(), "::1")
	if err != nil || !slices.Equal(gotV6, []netip.Addr{netip.MustParseAddr("::1")}) {
		t.Fatalf("LookupIPAddr(::1) = (%v, %v), want [::1]", gotV6, err)
	}
	if _, err := v6Only.LookupIPAddr(context.Background(), "127.0.0.1"); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("LookupIPAddr(127.0.0.1) under ipv6_only = %v, want ErrNoMatchingIPAddress", err)
	}

	wantFallbackIP := netip.MustParseAddr("192.0.2.55")
	failDoH := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer failDoH.Close()

	runWithMockUDPDNS(t, func(query []byte) ([]byte, bool) {
		_, qtype, ok := parseTestDNSQuery(query)
		if !ok {
			return nil, false
		}
		if qtype == testDNSTypeA {
			return buildTestDNSAddrResponse(query, []netip.Addr{wantFallbackIP}), true
		}
		return buildTestDNSAddrResponse(query, nil), true
	}, func(ctx2 context.Context, udpAddr string) {
		hybrid, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
			DoHURL:     failDoH.URL + "/dns-query",
			Servers:    []string{udpAddr},
			Preference: sys.IPPreferenceIPv4Only,
			Timeout:    time.Second,
			Transport:  failDoH.Client().Transport,
		})
		if err != nil {
			t.Fatalf("NewCustomDNSResolver(hybrid): %v", err)
		}
		defer func() { _ = hybrid.Close() }()

		got, err := hybrid.LookupIPAddr(ctx2, "fallback.example.test")
		if err != nil || !slices.Equal(got, []netip.Addr{wantFallbackIP}) {
			t.Fatalf("hybrid DoH->UDP fallback = (%v, %v), want [%v]", got, err, wantFallbackIP)
		}
	})
}

func runWithMockUDPDNS(
	t *testing.T,
	handler func(query []byte) ([]byte, bool),
	fn func(ctx context.Context, addr string),
) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock udp dns: %v", err)
	}

	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(_ context.Context) error {
			buf := make([]byte, 2048)
			for {
				nRead, peer, readErr := pc.ReadFrom(buf)
				if readErr != nil {
					return nil
				}
				query := slices.Clone(buf[:nRead])
				if resp, ok := handler(query); ok && len(resp) > 0 {
					_, _ = pc.WriteTo(resp, peer)
				}
			}
		}); err != nil {
			return err
		}
		fn(ctx, pc.LocalAddr().String())
		_ = pc.Close()
		return nil
	})
	if runErr != nil {
		t.Fatalf("mock udp dns nursery failed: %v", runErr)
	}
}

func parseTestDNSQuery(msg []byte) (name string, qtype uint16, ok bool) {
	if len(msg) < 17 {
		return "", 0, false
	}
	off := 12
	var labels []string
	for off < len(msg) {
		l := int(msg[off])
		off++
		if l == 0 {
			break
		}
		if off+l > len(msg) {
			return "", 0, false
		}
		labels = append(labels, strings.ToLower(string(msg[off:off+l])))
		off += l
	}
	if off+4 > len(msg) {
		return "", 0, false
	}
	return strings.Join(labels, "."), binary.BigEndian.Uint16(msg[off : off+2]), true
}

func buildTestDNSHeaderOnly(query []byte, rcode uint16) []byte {
	resp := slices.Clone(query)
	binary.BigEndian.PutUint16(resp[testDNSOffFlags:testDNSOffFlags+2], testDNSFlagsRespNOERROR|(rcode&0x000F))
	binary.BigEndian.PutUint16(resp[testDNSOffANCount:testDNSOffANCount+2], 0)
	binary.BigEndian.PutUint16(resp[testDNSOffNSCount:testDNSOffNSCount+2], 0)
	binary.BigEndian.PutUint16(resp[testDNSOffARCount:testDNSOffARCount+2], 0)
	return resp
}

func buildTestDNSAddrResponse(query []byte, addrs []netip.Addr) []byte {
	qEnd := testDNSHeaderSize
	for qEnd < len(query) {
		l := int(query[qEnd])
		qEnd++
		if l == 0 {
			break
		}
		qEnd += l
	}
	if qEnd+4 <= len(query) {
		qEnd += 4
	} else {
		qEnd = len(query)
	}
	resp := make([]byte, qEnd)
	copy(resp, query[:qEnd])
	binary.BigEndian.PutUint16(resp[testDNSOffFlags:testDNSOffFlags+2], testDNSFlagsRespNOERROR)
	binary.BigEndian.PutUint16(resp[testDNSOffQDCount:testDNSOffQDCount+2], 1)
	binary.BigEndian.PutUint16(resp[testDNSOffANCount:testDNSOffANCount+2], uint16(len(addrs)))
	binary.BigEndian.PutUint16(resp[testDNSOffNSCount:testDNSOffNSCount+2], 0)
	binary.BigEndian.PutUint16(resp[testDNSOffARCount:testDNSOffARCount+2], 0)

	for _, raw := range addrs {
		a := raw.Unmap()
		resp = appendDNSCompressionPtr(resp, testDNSQuestionQNameOff)
		if a.Is4() {
			resp = binary.BigEndian.AppendUint16(resp, testDNSTypeA)
			resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
			resp = binary.BigEndian.AppendUint32(resp, 60)
			resp = binary.BigEndian.AppendUint16(resp, 4)
			b4 := a.As4()
			resp = append(resp, b4[:]...)
		} else {
			resp = binary.BigEndian.AppendUint16(resp, testDNSTypeAAAA)
			resp = binary.BigEndian.AppendUint16(resp, testDNSClassIN)
			resp = binary.BigEndian.AppendUint32(resp, 60)
			resp = binary.BigEndian.AppendUint16(resp, 16)
			b16 := a.As16()
			resp = append(resp, b16[:]...)
		}
	}
	return resp
}
