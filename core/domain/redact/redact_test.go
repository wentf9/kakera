package redact_test

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
)

func TestURLRedactsUserinfoAndSensitiveQueryParams(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "clean url unchanged",
			in:   "https://mirror.example.com:8443/releases/ubuntu.iso?mirror=us&chunk=1#sha256",
			want: "https://mirror.example.com:8443/releases/ubuntu.iso?mirror=us&chunk=1#sha256",
		},
		{
			name: "userinfo user and pass",
			in:   "https://alice:s3cr3t@example.com/file.bin",
			want: "https://[REDACTED]@example.com/file.bin",
		},
		{
			name: "userinfo user only",
			in:   "https://alice@example.com/file.bin",
			want: "https://[REDACTED]@example.com/file.bin",
		},
		{
			name: "userinfo pass only",
			in:   "https://:s3cr3t@example.com/file.bin",
			want: "https://[REDACTED]@example.com/file.bin",
		},
		{
			name: "userinfo with unescaped at sign in password",
			in:   "https://alice:p@ss@w0rd@example.com:8080/dl",
			want: "https://[REDACTED]@example.com:8080/dl",
		},
		{
			name: "userinfo with backslash domain and ipv6 host",
			in:   `https://corp\alice:secret@[2001:db8::1]:8443/path?a=1`,
			want: "https://[REDACTED]@[2001:db8::1]:8443/path?a=1",
		},
		{
			name: "at sign in path preserved",
			in:   "https://example.com/users/alice@example.com/file.zip?dl=1",
			want: "https://example.com/users/alice@example.com/file.zip?dl=1",
		},
		{
			name: "protocol relative url",
			in:   "//user:pass@cdn.example.com/asset.tar.gz?token=abc123",
			want: "//[REDACTED]@cdn.example.com/asset.tar.gz?token=[REDACTED]",
		},
		{
			name: "pt tracker passkey preserves order and non-sensitive params",
			in:   "https://tracker.private.example/announce?info_hash=%aa%bb&passkey=pt_secret_999&port=51413&compact=1",
			want: "https://tracker.private.example/announce?info_hash=%aa%bb&passkey=[REDACTED]&port=51413&compact=1",
		},
		{
			name: "all brief sensitive params case insensitive",
			in: "https://api.example.com/dl?PASSKEY=1&Token=2&Access_Token=3&SIG=4&Signature=5&Auth=6" +
				"&Key=7&ApiKey=8&Api_Key=9&Secret=10&Password=11&Passwd=12&Pwd=13&Credential=14" +
				"&Session=15&Ticket=16&JWT=17&keep=ok",
			want: "https://api.example.com/dl?PASSKEY=[REDACTED]&Token=[REDACTED]&Access_Token=[REDACTED]" +
				"&SIG=[REDACTED]&Signature=[REDACTED]&Auth=[REDACTED]&Key=[REDACTED]&ApiKey=[REDACTED]" +
				"&Api_Key=[REDACTED]&Secret=[REDACTED]&Password=[REDACTED]&Passwd=[REDACTED]&Pwd=[REDACTED]" +
				"&Credential=[REDACTED]&Session=[REDACTED]&Ticket=[REDACTED]&JWT=[REDACTED]&keep=ok",
		},
		{
			name: "percent encoded sensitive param name",
			in:   "https://tracker.example/announce?%70asskey=mysecret&%54oken=tok123&id=42",
			want: "https://tracker.example/announce?%70asskey=[REDACTED]&%54oken=[REDACTED]&id=42",
		},
		{
			name: "semicolon query delimiter",
			in:   "https://example.com/dl?foo=1;passkey=secret;bar=2",
			want: "https://example.com/dl?foo=1;passkey=[REDACTED];bar=2",
		},
		{
			name: "duplicate sensitive params",
			in:   "https://example.com/dl?token=first&token=second&file=a.iso",
			want: "https://example.com/dl?token=[REDACTED]&token=[REDACTED]&file=a.iso",
		},
		{
			name: "oauth fragment and spa hash query",
			in:   "https://app.example.com/cb#access_token=jwt_secret&token_type=bearer",
			want: "https://app.example.com/cb#access_token=[REDACTED]&token_type=bearer",
		},
		{
			name: "spa hash route with query",
			in:   "https://app.example.com/#/download?secret=mysec&tab=active",
			want: "https://app.example.com/#/download?secret=[REDACTED]&tab=active",
		},
		{
			name: "magnet uri with encoded tracker passkey",
			in:   "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Linux&tr=https%3A%2F%2Fpt.example%2Fannounce%3Fpasskey%3Dtop_pt_key",
			want: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Linux&tr=https%3A%2F%2Fpt.example%2Fannounce%3Fpasskey%3D[REDACTED]",
		},
		{
			name: "magnet uri with clean tracker preserved verbatim",
			in:   "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce",
			want: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce",
		},
		{
			name: "nested url in path and query",
			in:   "https://cdn.example/fetch/https://u1:p1@origin.example/f?next=https://u2:p2@other.example/g?sig=abc",
			want: "https://cdn.example/fetch/https://[REDACTED]@origin.example/f?next=https://[REDACTED]@other.example/g?sig=[REDACTED]",
		},
		{
			name: "malformed url with bad port spaces control chars and bad percent",
			in:   "http://user:pass@bad host:notaport/file%zz\x00?token=leak123&x=1",
			want: "http://[REDACTED]@bad host:notaport/file%zz\x00?token=[REDACTED]&x=1",
		},
		{
			name: "malformed schemeless colon slash slash",
			in:   "://user:pass@host/path?api_key=k999",
			want: "://[REDACTED]@host/path?api_key=[REDACTED]",
		},
		{
			name: "double question mark malformed query",
			in:   "https://example.com/a?foo=1?token=secret99",
			want: "https://example.com/a?foo=1?token=[REDACTED]",
		},
		{
			name: "preserves outer whitespace",
			in:   "  https://u:p@example.com/?pwd=abc  ",
			want: "  https://[REDACTED]@example.com/?pwd=[REDACTED]  ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.URL(tc.in)
			if got != tc.want {
				t.Fatalf("URL(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if again := redact.URL(got); again != got {
				t.Fatalf("URL not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}

func TestProxyURLRedaction(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"http://alice:secret@proxy.lan:8080", "http://[REDACTED]@proxy.lan:8080"},
		{"https://alice:p@ss@proxy.lan:8443", "https://[REDACTED]@proxy.lan:8443"},
		{"socks5://bob:hunter2@127.0.0.1:1080", "socks5://[REDACTED]@127.0.0.1:1080"},
		{"socks5h://bob:hunter2@[::1]:1080", "socks5h://[REDACTED]@[::1]:1080"},
		{"alice:secret@proxy.lan:8080", "[REDACTED]@proxy.lan:8080"},
		{"alice:p@ss@proxy.lan:8080", "[REDACTED]@proxy.lan:8080"},
		{"alice@proxy.lan:8080", "[REDACTED]@proxy.lan:8080"},
		{"proxy.lan:8080", "proxy.lan:8080"},
		{"[::1]:1080", "[::1]:1080"},
		{"socks5://u:p@bad host:abc/?token=xyz", "socks5://[REDACTED]@bad host:abc/?token=[REDACTED]"},
	}

	for _, tc := range cases {
		got := redact.ProxyURL(tc.in)
		if got != tc.want {
			t.Fatalf("ProxyURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if again := redact.ProxyURL(got); again != got {
			t.Fatalf("ProxyURL not idempotent: first=%q second=%q", got, again)
		}
	}
}

func TestHeadersAndHeaderSliceRedaction(t *testing.T) {
	sensitive := []string{
		"Authorization", "authorization", "Proxy-Authorization", "PROXY-AUTHORIZATION",
		"Cookie", "Set-Cookie", "X-Api-Key", "x-api-key", "X-Auth-Token", "X-RPC-Secret",
	}
	for _, h := range sensitive {
		if !redact.IsSensitiveHeader(h) {
			t.Fatalf("IsSensitiveHeader(%q) = false, want true", h)
		}
		if got := redact.HeaderValue(h, "secret-val"); got != redact.Placeholder {
			t.Fatalf("HeaderValue(%q) = %q, want %q", h, got, redact.Placeholder)
		}
	}

	if redact.HeaderValue("User-Agent", "Kakera/1.0") != "Kakera/1.0" {
		t.Fatal("non-sensitive header User-Agent must be preserved")
	}
	if got := redact.HeaderValue("Referer", "https://u:p@site.example/page?token=sec123"); got != "https://[REDACTED]@site.example/page?token=[REDACTED]" {
		t.Fatalf("HeaderValue(Referer) = %q", got)
	}
	if got := redact.HeaderValue("Location", "https://cdn.example/dl?sig=my_sig&id=1"); got != "https://cdn.example/dl?sig=[REDACTED]&id=1" {
		t.Fatalf("HeaderValue(Location) = %q", got)
	}
	if got := redact.HeaderValue("Link", `<https://u:p@cdn.example/f?token=t1>; rel="preload"`); got != `<https://[REDACTED]@cdn.example/f?token=[REDACTED]>; rel="preload"` {
		t.Fatalf("HeaderValue(Link) = %q", got)
	}

	if redact.Headers(nil) != nil {
		t.Fatal("Headers(nil) must return nil")
	}
	origMap := map[string][]string{
		"Authorization":       {"Bearer secret-jwt"},
		"Proxy-Authorization": {"Basic dXNlcjpwYXNz"},
		"Cookie":              {"sid=abc", "csrf=def"},
		"User-Agent":          {"Kakera/1.0"},
		"Empty":               nil,
	}
	redactedMap := redact.Headers(origMap)
	if !slices.Equal(redactedMap["Authorization"], []string{redact.Placeholder}) ||
		!slices.Equal(redactedMap["Proxy-Authorization"], []string{redact.Placeholder}) ||
		!slices.Equal(redactedMap["Cookie"], []string{redact.Placeholder, redact.Placeholder}) ||
		!slices.Equal(redactedMap["User-Agent"], []string{"Kakera/1.0"}) ||
		redactedMap["Empty"] != nil {
		t.Fatalf("Headers output unexpected: %#v", redactedMap)
	}
	if origMap["Authorization"][0] != "Bearer secret-jwt" {
		t.Fatal("Headers mutated caller map")
	}

	if redact.HeaderSlice(nil) != nil {
		t.Fatal("HeaderSlice(nil) must return nil")
	}
	origLines := []string{
		"Authorization: Bearer top-secret",
		"x-api-key: key-12345",
		"X-Auth-Token: tok-987",
		"Set-Cookie: session=abc; HttpOnly",
		"Referer: https://u:p@host/p?passkey=ptkey",
		"Range: bytes=0-1023",
		"malformed-line token:rpc_secret_77",
	}
	gotLines := redact.HeaderSlice(origLines)
	wantLines := []string{
		"Authorization: [REDACTED]",
		"x-api-key: [REDACTED]",
		"X-Auth-Token: [REDACTED]",
		"Set-Cookie: [REDACTED]",
		"Referer: https://[REDACTED]@host/p?passkey=[REDACTED]",
		"Range: bytes=0-1023",
		"malformed-line token:[REDACTED]",
	}
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("HeaderSlice mismatch:\n got: %#v\nwant: %#v", gotLines, wantLines)
	}
	if origLines[0] != "Authorization: Bearer top-secret" {
		t.Fatal("HeaderSlice mutated caller slice")
	}
}

func TestTextAndErrorRedaction(t *testing.T) {
	if redact.Error(nil) != "" {
		t.Fatal("Error(nil) must return empty string")
	}
	if redact.Text("") != "" {
		t.Fatal("Text(\"\") must return empty string")
	}

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "go http get error with userinfo and query",
			in:   `Get "https://alice:hunter2@dl.example.com/file.iso?passkey=pt999&chunk=2": context deadline exceeded`,
			want: `Get "https://[REDACTED]@dl.example.com/file.iso?passkey=[REDACTED]&chunk=2": context deadline exceeded`,
		},
		{
			name: "socks5 proxy error",
			in:   "proxyconnect tcp: socks5://bob:s3cr3t@127.0.0.1:1080: EOF",
			want: "proxyconnect tcp: socks5://[REDACTED]@127.0.0.1:1080: EOF",
		},
		{
			name: "aria2 rpc token prefix",
			in:   `rpc auth failed for params=["token:my-rpc-secret-99", ["https://u:p@host/a?token=qtok"]]`,
			want: `rpc auth failed for params=["token:[REDACTED]", ["https://[REDACTED]@host/a?token=[REDACTED]"]]`,
		},
		{
			name: "aria2 rpc token preserves english prose with space after colon",
			in:   "invalid token: expected string at offset 12",
			want: "invalid token: expected string at offset 12",
		},
		{
			name: "embedded magnet uri in error",
			in:   "failed resolving magnet:?xt=urn:btih:abc&tr=https%3A%2F%2Fpt.site%2Fann%3Fpasskey%3Dmyptsecret, retrying",
			want: "failed resolving magnet:?xt=urn:btih:abc&tr=https%3A%2F%2Fpt.site%2Fann%3Fpasskey%3D[REDACTED], retrying",
		},
		{
			name: "inline authorization header in error",
			in:   "upstream rejected Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig from peer",
			want: "upstream rejected Authorization: [REDACTED] from peer",
		},
		{
			name: "multiline http headers in diagnostic dump",
			in:   "GET /file HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer myjwt\r\nCookie: sid=xyz\r\nUser-Agent: Kakera\r\n",
			want: "GET /file HTTP/1.1\r\nHost: example.com\r\nAuthorization: [REDACTED]\r\nCookie: [REDACTED]\r\nUser-Agent: Kakera\r\n",
		},
		{
			name: "free text sensitive key values",
			in:   `config error: rpc-secret="topsecret" passkey=abc123 host=127.0.0.1 key=dir`,
			want: `config error: rpc-secret="[REDACTED]" passkey=[REDACTED] host=127.0.0.1 key=dir`,
		},
		{
			name: "url prefixed by underscore identifier still redacted",
			in:   "err_http://u:p@host.local/p?secret=xyz",
			want: "err_http://[REDACTED]@host.local/p?secret=[REDACTED]",
		},
		{
			name: "url in parentheses and brackets",
			in:   "failed (https://u:p@host.local/p?sig=abc), see [https://host.local/?jwt=def]",
			want: "failed (https://[REDACTED]@host.local/p?sig=[REDACTED]), see [https://host.local/?jwt=[REDACTED]]",
		},
		{
			name: "inline digest authorization header multi-param",
			in:   `http err: Authorization: Digest username="bob", realm="x", response="deadbeefsecret"`,
			want: `http err: Authorization: [REDACTED]`,
		},
		{
			name: "inline proxy-authorization digest with trailing prose",
			in:   `proxy failed: Proxy-Authorization: Digest username="alice", qop=auth, nc=00000001, response="cafebabe" on dial`,
			want: `proxy failed: Proxy-Authorization: [REDACTED] on dial`,
		},
		{
			name: "inline aws4 authorization multi-param",
			in:   `s3 err: Authorization: AWS4-HMAC-SHA256 Credential=AKIA123/2026/us/s3/aws4_request, SignedHeaders=host, Signature=deadbeef`,
			want: `s3 err: Authorization: [REDACTED]`,
		},
		{
			name: "inline cookie header in free text",
			in:   "http err: Cookie: sid=supersecret123",
			want: "http err: Cookie: [REDACTED]",
		},
		{
			name: "inline multi-pair cookie header with trailing prose",
			in:   "http err: Cookie: sid=supersecret123; csrftoken=abc456 from upstream",
			want: "http err: Cookie: [REDACTED] from upstream",
		},
		{
			name: "inline set-cookie header with attributes",
			in:   "http err: Set-Cookie: session=xyz999; Path=/; HttpOnly; Secure; SameSite=Strict",
			want: "http err: Set-Cookie: [REDACTED]",
		},
		{
			name: "inline x-api-key and x-auth-token headers",
			in:   "rejected X-API-Key: sk_live_secret123 and X-Auth-Token: tok_secret456, retrying",
			want: "rejected X-API-Key: [REDACTED] and X-Auth-Token: [REDACTED], retrying",
		},
		{
			name: "standalone bearer token without authorization header",
			in:   "upstream rejected Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig from peer",
			want: "upstream rejected Bearer [REDACTED] from peer",
		},
		{
			name: "free text session variants and pwd",
			in:   "err: session=s1 session_id=s2 session-id=s3 sessionid=s4 pwd=my_pwd ticket=t1 ok=1",
			want: "err: session=[REDACTED] session_id=[REDACTED] session-id=[REDACTED] sessionid=[REDACTED] pwd=[REDACTED] ticket=[REDACTED] ok=1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.Error(errors.New(tc.in))
			if got != tc.want {
				t.Fatalf("Error(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if again := redact.Text(got); again != got {
				t.Fatalf("Text not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}

func FuzzRedactURL(f *testing.F) {
	f.Add("alice", "s3cr3tPass", "ptPasskey999", "https://example.com/file")
	f.Add("u@corp", "p@ss:123", "tok_ABC-123", "://bad@host:abc/p%zz")
	f.Add("admin", "hunter2", "sigValueXYZ", "magnet:?xt=urn:btih:1234")
	f.Add("user1", "pass1", "mySecretVal", "http://host/path?a=1;b=2#frag")

	f.Fuzz(func(t *testing.T, user, pass, secretVal, raw string) {
		outRaw := redact.URL(raw)
		if again := redact.URL(outRaw); again != outRaw {
			t.Fatalf("URL not idempotent on raw=%q: first=%q second=%q", raw, outRaw, again)
		}

		u := sanitizeSecretToken(user, "fuzzuser99")
		p := sanitizeSecretToken(pass, "fuzzpass99")
		s := sanitizeSecretToken(secretVal, "fuzzsec999")

		candidates := []string{
			"https://" + u + ":" + p + "@dl.example.com:8443/path/file.bin?passkey=" + s + "&rsskey=" + s + "&dl_key=" + s + "&keep=1",
			"http://" + u + ":" + p + "@bad host:port/p%zz?token=" + s + ";api_key=" + s + ";dl-key=" + s + "#access_token=" + s,
			"magnet:?xt=urn:btih:0123456789abcdef&tr=" +
				url.QueryEscape("https://"+u+":"+p+"@pt.example/announce?passkey="+s) +
				"&xs=" + url.QueryEscape("https://pt.example/download.php?id=7&dlkey="+s+"&rss_key="+s),
			"socks5://" + u + ":" + p + "@[::1]:1080/?secret=" + s + "&rss-key=" + s,
		}
		for _, in := range candidates {
			got := redact.URL(in)
			assertSecretsAbsent(t, "URL", in, got, u, p, s)
			if again := redact.URL(got); again != got {
				t.Fatalf("URL not idempotent: in=%q first=%q second=%q", in, got, again)
			}
		}

		proxyIn := u + ":" + p + "@proxy.example.com:1080"
		proxyOut := redact.ProxyURL(proxyIn)
		assertSecretsAbsent(t, "ProxyURL", proxyIn, proxyOut, u, p)
	})
}

func FuzzRedactText(f *testing.F) {
	f.Add("alice", "s3cr3tPass", "rpcSecret999", "Get error")
	f.Add("bob", "p@ssword", "myToken_12345", "proxyconnect tcp: failed")
	f.Add("user", "hunter2", "ptPasskeyABC", "Authorization: Bearer foo\nHost: x")
	f.Add("alice", "s3cr3tPass", "rpcSecret999", "token=\"")
	f.Add("alice", "s3cr3tPass", "rpcSecret999", "token=\"\\")
	f.Add("alice", "s3cr3tPass", "rpcSecret999", "password='")
	f.Add("alice", "s3cr3tPass", "rpcSecret999", "Authorization: raw\rHost: x")

	f.Fuzz(func(t *testing.T, user, pass, secretVal, prefix string) {
		outPrefix := redact.Text(prefix)
		if strings.Count(outPrefix, "\n") != strings.Count(prefix, "\n") ||
			strings.Count(outPrefix, "\r") != strings.Count(prefix, "\r") {
			t.Fatalf("Text altered line breaks on raw=%q: out=%q", prefix, outPrefix)
		}
		if again := redact.Text(outPrefix); again != outPrefix {
			t.Fatalf("Text not idempotent on raw=%q: first=%q second=%q", prefix, outPrefix, again)
		}

		u := sanitizeSecretToken(user, "fuzzuser88")
		p := sanitizeSecretToken(pass, "fuzzpass88")
		s := sanitizeSecretToken(secretVal, "fuzzsec888")

		candidates := []string{
			`Get "https://` + u + `:` + p + `@dl.example.com/a?passkey=` + s + `&rsskey=` + s + `&dl-key=` + s + `": timeout`,
			`rpc error params=["token:` + s + `", ["socks5://` + u + `:` + p + `@127.0.0.1:1080"]]`,
			"Authorization: Bearer " + s + "\r\nCookie: sid=" + s + "\r\nHost: example.com",
			"Authorization: " + s + "\rHost: example.com",
			"upstream failed Authorization: Basic " + s + " rpc-secret=" + s + " passkey=" + s + " rss_key=" + s + " dlkey=" + s,
			`http err: Authorization: Digest username="` + u + `", realm="x", response="` + s + `"`,
			"http err: Cookie: sid=" + s + "; csrf=" + p + " and X-API-Key: " + s + " X-Auth-Token: " + p,
			"http err: Set-Cookie: sid=" + s + "; Path=/; HttpOnly",
			"rejected Bearer " + s + " session=" + s + " session_id=" + p + " session-id=" + s +
				" sessionid=" + p + " pwd=" + p + " rss-key=" + s + " dl_key=" + p,
			"token=\"" + s + "\nkeep=1",
			"password='" + p + "\r\nkeep=1",
			"secret=\"" + s + "\\\nkeep=1",
			`api_key="` + s + `\"` + p + `" keep=1`,
		}
		for _, in := range candidates {
			got := redact.Text(in)
			if strings.Count(got, "\n") != strings.Count(in, "\n") ||
				strings.Count(got, "\r") != strings.Count(in, "\r") {
				t.Fatalf("Text altered line breaks:\n in: %q\nout: %q", in, got)
			}
			assertSecretsAbsent(t, "Text", in, got, u, p, s)
			if again := redact.Text(got); again != got {
				t.Fatalf("Text not idempotent: in=%q first=%q second=%q", in, got, again)
			}
		}
	})
}

func sanitizeSecretToken(raw, fallback string) string {
	var b strings.Builder
	for i := range len(raw) {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	s := b.String()
	if len(s) < 6 || strings.Contains("REDACTED", strings.ToUpper(s)) || strings.Contains("example", strings.ToLower(s)) {
		return fallback
	}
	return "sec_" + s
}

func assertSecretsAbsent(t *testing.T, fn, in, out string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if strings.Contains(out, sec) {
			t.Fatalf("%s leaked secret %q:\n in: %q\nout: %q", fn, sec, in, out)
		}
	}
}

func TestTrackerURLRedaction(t *testing.T) {
	const hex32 = "0123456789abcdef0123456789abcdef"
	const uuidPass = "550e8400-e29b-41d4-a716-446655440000"
	const alnumPass = "ptSecretPasskey_98765432"

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "https leading 32-hex passkey before announce",
			in:   "https://pt.example/" + hex32 + "/announce",
			want: "https://pt.example/[REDACTED]/announce",
		},
		{
			name: "https leading 32-hex passkey before announce.php",
			in:   "https://pt.example/" + hex32 + "/announce.php",
			want: "https://pt.example/[REDACTED]/announce.php",
		},
		{
			name: "https trailing 32-hex passkey after announce",
			in:   "https://pt.example/announce/" + hex32,
			want: "https://pt.example/announce/[REDACTED]",
		},
		{
			name: "https trailing passkey after announce.php with trailing slash",
			in:   "https://pt.example/announce.php/" + alnumPass + "/",
			want: "https://pt.example/announce.php/[REDACTED]/",
		},
		{
			name: "udp leading 32-hex passkey before announce",
			in:   "udp://pt.example:6969/" + hex32 + "/announce",
			want: "udp://pt.example:6969/[REDACTED]/announce",
		},
		{
			name: "wss uuid passkey before announce",
			in:   "wss://pt.example/a/" + uuidPass + "/announce",
			want: "wss://pt.example/a/[REDACTED]/announce",
		},
		{
			name: "combined userinfo path passkey and pt query params",
			in:   "https://u1:s3cr3t@pt.example/" + hex32 + "/announce?torrent_pass=tp99&authkey=ak88&pid=pid77&uk=uk66&compact=1",
			want: "https://[REDACTED]@pt.example/[REDACTED]/announce?torrent_pass=[REDACTED]&authkey=[REDACTED]&pid=[REDACTED]&uk=[REDACTED]&compact=1",
		},
		{
			name: "public tracker /announce preserved",
			in:   "https://tracker.opentrackr.org:1337/announce",
			want: "https://tracker.opentrackr.org:1337/announce",
		},
		{
			name: "public udp tracker /announce preserved",
			in:   "udp://tracker.opentrackr.org:1337/announce",
			want: "udp://tracker.opentrackr.org:1337/announce",
		},
		{
			name: "public /scrape preserved",
			in:   "https://tracker.example/scrape",
			want: "https://tracker.example/scrape",
		},
		{
			name: "public /tracker/announce preserved",
			in:   "https://tracker.example/tracker/announce",
			want: "https://tracker.example/tracker/announce",
		},
		{
			name: "public descriptive slug before announce preserved",
			in:   "https://tracker.example/public-bittorrent-tracker/announce",
			want: "https://tracker.example/public-bittorrent-tracker/announce",
		},
		{
			name: "invalid utf8 sanitized cleanly",
			in:   "https://pt.example/" + hex32 + "/announce?foo=\xff",
			want: "https://pt.example/[REDACTED]/announce?foo=\uFFFD",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.TrackerURL(tc.in)
			if got != tc.want {
				t.Fatalf("TrackerURL(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("TrackerURL returned invalid UTF-8: %q", got)
			}
			if again := redact.TrackerURL(got); again != got {
				t.Fatalf("TrackerURL not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}

func TestMagnetURLRecursiveTrackerAndSourceRedaction(t *testing.T) {
	const ih = "0123456789abcdef0123456789abcdef01234567"
	const hex32 = "deadbeef0123456789abcdef01234567"

	cases := []struct {
		name      string
		in        string
		want      string
		mustKeep  []string
		mustScrub []string
	}{
		{
			name: "magnet with encoded path-passkey tracker userinfo and ws/as/xs",
			in: "magnet:?xt=urn:btih:" + ih + "&dn=Ubuntu+24.04" +
				"&tr=" + url.QueryEscape("https://u1:secret1@pt.example/"+hex32+"/announce?torrent_pass=tp1&authkey=ak1&pid=p1&uk=u1") +
				"&ws=" + url.QueryEscape("https://wsuser:wspass@cdn.example/file.iso?token=wstok") +
				"&as=" + url.QueryEscape("https://cdn2.example/file.iso?sig=assig") +
				"&xs=" + url.QueryEscape("https://meta.example/x.torrent?passkey=xspass") +
				"&tr=" + url.QueryEscape("udp://tracker.opentrackr.org:1337/announce"),
			mustKeep:  []string{"xt=urn:btih:" + ih, "dn=Ubuntu+24.04", "tracker.opentrackr.org"},
			mustScrub: []string{"u1", "secret1", hex32, "tp1", "ak1", "wsuser", "wspass", "wstok", "assig", "xspass"},
		},
		{
			name: "magnet with unencoded tracker path passkey and top-level sensitive param",
			in:   "magnet:?xt=urn:btih:" + ih + "&dn=Release&authkey=top_ak&tr=udp://pt.example:6969/" + hex32 + "/announce",
			want: "magnet:?xt=urn:btih:" + ih + "&dn=Release&authkey=[REDACTED]&tr=udp://pt.example:6969/[REDACTED]/announce",
		},
		{
			name: "magnet with invalid utf8 sanitized",
			in:   "magnet:?xt=urn:btih:" + ih + "&dn=Bad\xffName&tr=https://pt.example/" + hex32 + "/announce",
			want: "magnet:?xt=urn:btih:" + ih + "&dn=Bad\uFFFDName&tr=https://pt.example/[REDACTED]/announce",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertMagnetRedactionCase(t, tc.in, tc.want, tc.mustKeep, tc.mustScrub)
		})
	}

	errIn := `announce failed: Get "https://pt.example/` + hex32 + `/announce?torrent_pass=tp_secret&authkey=ak_secret": timeout`
	errGot := redact.Text(errIn)
	errWant := `announce failed: Get "https://pt.example/[REDACTED]/announce?torrent_pass=[REDACTED]&authkey=[REDACTED]": timeout`
	if errGot != errWant {
		t.Fatalf("Text(%q)\n got: %q\nwant: %q", errIn, errGot, errWant)
	}
}

func assertMagnetRedactionCase(t *testing.T, in, want string, mustKeep, mustScrub []string) {
	t.Helper()
	got := redact.URL(in)
	if !utf8.ValidString(got) {
		t.Fatalf("URL returned invalid UTF-8: %q", got)
	}
	if want != "" && got != want {
		t.Fatalf("URL(%q)\n got: %q\nwant: %q", in, got, want)
	}
	for _, keep := range mustKeep {
		if !strings.Contains(got, keep) {
			t.Fatalf("URL dropped expected substring %q in %q", keep, got)
		}
	}
	for _, sec := range mustScrub {
		if strings.Contains(got, sec) {
			t.Fatalf("URL leaked secret %q in %q", sec, got)
		}
	}
	if again := redact.URL(got); again != got {
		t.Fatalf("URL not idempotent:\nfirst:  %q\nsecond: %q", got, again)
	}
}

func TestPTRSSQueryParamsRedaction(t *testing.T) {
	for _, key := range []string{
		"rsskey", "RSSKEY", " rsskey ",
		"rss_key", "RSS_Key",
		"rss-key", "Rss-Key",
		"dlkey", "DLKEY",
		"dl_key", "Dl_Key",
		"dl-key", "DL-KEY",
	} {
		if !redact.IsSensitiveQueryParam(key) {
			t.Fatalf("IsSensitiveQueryParam(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"rss", "dl", "feed_id", "cat", "rows", "key_id"} {
		if redact.IsSensitiveQueryParam(key) {
			t.Fatalf("IsSensitiveQueryParam(%q) = true, want false", key)
		}
	}

	const ih = "0123456789abcdef0123456789abcdef01234567"
	const hex32 = "deadbeef0123456789abcdef01234567"

	urlCases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "pt rss feed with all 6 rss and dl key variants",
			in: "https://pt.example/torrentrss.php?rows=50&cat=401" +
				"&rsskey=rk1&rss_key=rk2&rss-key=rk3&dlkey=dk1&dl_key=dk2&dl-key=dk3&https=1",
			want: "https://pt.example/torrentrss.php?rows=50&cat=401" +
				"&rsskey=[REDACTED]&rss_key=[REDACTED]&rss-key=[REDACTED]" +
				"&dlkey=[REDACTED]&dl_key=[REDACTED]&dl-key=[REDACTED]&https=1",
		},
		{
			name: "mixed case and percent-encoded pt rss param names",
			in: "https://pt.example/rss.xml?RSSKEY=a1&%72ss_key=a2&%72ss-key=a3" +
				"&DLKEY=b1&%64l_key=b2&%64l-key=b3&id=99",
			want: "https://pt.example/rss.xml?RSSKEY=[REDACTED]&%72ss_key=[REDACTED]&%72ss-key=[REDACTED]" +
				"&DLKEY=[REDACTED]&%64l_key=[REDACTED]&%64l-key=[REDACTED]&id=99",
		},
		{
			name: "semicolon delimiter duplicates and fragment",
			in: "https://pt.example/dl.php?id=7;rsskey=first;rsskey=second;dl_key=dk9" +
				"#rss-key=frag1&dl-key=frag2&tab=1",
			want: "https://pt.example/dl.php?id=7;rsskey=[REDACTED];rsskey=[REDACTED];dl_key=[REDACTED]" +
				"#rss-key=[REDACTED]&dl-key=[REDACTED]&tab=1",
		},
		{
			name: "nested unencoded redirect url with pt rss keys",
			in:   "https://proxy.example/fetch?next=https://pt.example/download.php?id=42&dlkey=sec_dl&rss_key=sec_rss",
			want: "https://proxy.example/fetch?next=https://pt.example/download.php?id=42&dlkey=[REDACTED]&rss_key=[REDACTED]",
		},
		{
			name: "nested percent-encoded redirect url with pt rss keys",
			in: "https://proxy.example/fetch?next=" +
				url.QueryEscape("https://pt.example/rss.php?cat=1&rsskey=enc_rk&dl-key=enc_dk"),
			want: "https://proxy.example/fetch?next=" +
				"https%3A%2F%2Fpt.example%2Frss.php%3Fcat%3D1%26rsskey%3D[REDACTED]%26dl-key%3D[REDACTED]",
		},
		{
			name: "magnet with top-level and unencoded xs/ws/as/tr pt rss keys",
			in: "magnet:?xt=urn:btih:" + ih + "&dn=Episode+01&rsskey=top_rk&dl-key=top_dk" +
				"&xs=https://pt.example/download.php?dlkey=xs_dk&dl_key=top_dk2" +
				"&ws=https://cdn.example/f.mkv?rss_key=ws_rk" +
				"&as=https://cdn2.example/f.mkv?rss-key=as_rk" +
				"&tr=https://pt.example/announce?dl-key=tr_dk",
			want: "magnet:?xt=urn:btih:" + ih + "&dn=Episode+01&rsskey=[REDACTED]&dl-key=[REDACTED]" +
				"&xs=https://pt.example/download.php?dlkey=[REDACTED]&dl_key=[REDACTED]" +
				"&ws=https://cdn.example/f.mkv?rss_key=[REDACTED]" +
				"&as=https://cdn2.example/f.mkv?rss-key=[REDACTED]" +
				"&tr=https://pt.example/announce?dl-key=[REDACTED]",
		},
	}

	for _, tc := range urlCases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.URL(tc.in)
			if got != tc.want {
				t.Fatalf("URL(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if again := redact.URL(got); again != got {
				t.Fatalf("URL not idempotent: first=%q second=%q", got, again)
			}
		})
	}

	magnetEncoded := "magnet:?xt=urn:btih:" + ih + "&dn=Season+01" +
		"&xs=" + url.QueryEscape("https://pt.example/download.php?id=123&dlkey=secret_dlk&dl_key=secret_dl_k&dl-key=secret_dlhk") +
		"&ws=" + url.QueryEscape("https://pt.example/feed.xml?rsskey=secret_rssk&rss_key=secret_rss_k&rss-key=secret_rsshk") +
		"&tr=" + url.QueryEscape("https://pt.example/"+hex32+"/announce?rsskey=tr_rssk&dlkey=tr_dlk")
	assertMagnetRedactionCase(
		t,
		magnetEncoded,
		"",
		[]string{"xt=urn:btih:" + ih, "dn=Season+01", "id%3D123"},
		[]string{
			"secret_dlk", "secret_dl_k", "secret_dlhk",
			"secret_rssk", "secret_rss_k", "secret_rsshk",
			hex32, "tr_rssk", "tr_dlk",
		},
	)

	trackerIn := "https://pt.example/" + hex32 + "/announce?rsskey=rk_secret&dl_key=dk_secret&dl-key=dhk_secret&compact=1"
	trackerWant := "https://pt.example/[REDACTED]/announce?rsskey=[REDACTED]&dl_key=[REDACTED]&dl-key=[REDACTED]&compact=1"
	if got := redact.TrackerURL(trackerIn); got != trackerWant {
		t.Fatalf("TrackerURL(%q)\n got: %q\nwant: %q", trackerIn, got, trackerWant)
	}

	gotRef := redact.HeaderValue("Referer", "https://pt.example/rss.php?rsskey=ref_rk&dl_key=ref_dk")
	if wantRef := "https://pt.example/rss.php?rsskey=[REDACTED]&dl_key=[REDACTED]"; gotRef != wantRef {
		t.Fatalf("HeaderValue(Referer) = %q, want %q", gotRef, wantRef)
	}
	gotLoc := redact.HeaderValue("Location", "https://pt.example/dl.php?dlkey=loc_dk&dl-key=loc_dhk&id=5")
	if wantLoc := "https://pt.example/dl.php?dlkey=[REDACTED]&dl-key=[REDACTED]&id=5"; gotLoc != wantLoc {
		t.Fatalf("HeaderValue(Location) = %q, want %q", gotLoc, wantLoc)
	}

	textCases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "http get error with pt rss url",
			in:   `Get "https://pt.example/rss.php?cat=401&rsskey=pt_rk_999&dlkey=pt_dk_888": dial tcp: i/o timeout`,
			want: `Get "https://pt.example/rss.php?cat=401&rsskey=[REDACTED]&dlkey=[REDACTED]": dial tcp: i/o timeout`,
		},
		{
			name: "free text pt rss key value pairs",
			in: `feed err: rsskey=rk1 rss_key=rk2 rss-key="rk3" ` +
				`dlkey=dk1 dl_key='dk2' dl-key=dk3 feed_id=42`,
			want: `feed err: rsskey=[REDACTED] rss_key=[REDACTED] rss-key="[REDACTED]" ` +
				`dlkey=[REDACTED] dl_key='[REDACTED]' dl-key=[REDACTED] feed_id=42`,
		},
	}
	for _, tc := range textCases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.Error(errors.New(tc.in))
			if got != tc.want {
				t.Fatalf("Error(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if again := redact.Text(got); again != got {
				t.Fatalf("Text not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}

func TestTextQuotedAndMultilineRedaction(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		secrets []string
	}{
		{
			name:    "unclosed empty double quote before lf preserves probe line",
			in:      "token=\"\nhttps://user:hunter2@example.com/file token:hunter2",
			want:    "token=\"\nhttps://[REDACTED]@example.com/file token:[REDACTED]",
			secrets: []string{"hunter2"},
		},
		{
			name:    "unclosed empty single quote before lf preserves probe line",
			in:      "token='\nhttps://user:hunter2@example.com/file token:hunter2",
			want:    "token='\nhttps://[REDACTED]@example.com/file token:[REDACTED]",
			secrets: []string{"hunter2"},
		},
		{
			name:    "unclosed double quote with secret before lf",
			in:      "token=\"my_secret_val\nnext line keep=ok",
			want:    "token=\"[REDACTED]\nnext line keep=ok",
			secrets: []string{"my_secret_val"},
		},
		{
			name:    "unclosed single quote with secret before lf",
			in:      "password='my_secret_val\nnext line keep=ok",
			want:    "password='[REDACTED]\nnext line keep=ok",
			secrets: []string{"my_secret_val"},
		},
		{
			name:    "unclosed double quote before crlf",
			in:      "token=\"my_secret_val\r\nnext line",
			want:    "token=\"[REDACTED]\r\nnext line",
			secrets: []string{"my_secret_val"},
		},
		{
			name:    "unclosed single quote before crlf",
			in:      "secret='my_secret_val\r\nnext line",
			want:    "secret='[REDACTED]\r\nnext line",
			secrets: []string{"my_secret_val"},
		},
		{
			name: "unclosed empty quotes before crlf",
			in:   "token=\"\r\npassword='\r\nkeep=ok",
			want: "token=\"\r\npassword='\r\nkeep=ok",
		},
		{
			name:    "unclosed double and single quotes before bare cr",
			in:      "token=\"sec_one\rpassword='sec_two\rkeep=ok",
			want:    "token=\"[REDACTED]\rpassword='[REDACTED]\rkeep=ok",
			secrets: []string{"sec_one", "sec_two"},
		},
		{
			name:    "unclosed quotes at eof",
			in:      "token=\"eof_secret",
			want:    "token=\"[REDACTED]",
			secrets: []string{"eof_secret"},
		},
		{
			name:    "unclosed single quote at eof",
			in:      "api_key='eof_secret",
			want:    "api_key='[REDACTED]",
			secrets: []string{"eof_secret"},
		},
		{
			name: "unclosed empty quote at eof",
			in:   "token=\"",
			want: "token=\"",
		},
		{
			name:    "trailing backslash before lf does not escape newline",
			in:      "token=\"sec_slash\\\nhttps://user:hunter2@example.com/file token:hunter2",
			want:    "token=\"[REDACTED]\nhttps://[REDACTED]@example.com/file token:[REDACTED]",
			secrets: []string{"sec_slash", "hunter2"},
		},
		{
			name:    "bare backslash inside unclosed quote before lf",
			in:      "token=\"\\\nprobe",
			want:    "token=\"[REDACTED]\nprobe",
			secrets: []string{"\\"},
		},
		{
			name:    "trailing backslash before crlf does not escape crlf",
			in:      "password='sec_slash\\\r\nnext line",
			want:    "password='[REDACTED]\r\nnext line",
			secrets: []string{"sec_slash"},
		},
		{
			name:    "closed multi-token double quote with spaces and delimiters",
			in:      `rpc-secret="my top secret; with spaces & stuff" host=127.0.0.1`,
			want:    `rpc-secret="[REDACTED]" host=127.0.0.1`,
			secrets: []string{"my top secret", "with spaces", "stuff"},
		},
		{
			name:    "closed multi-token single quote with spaces and delimiters",
			in:      `password='first part, second part; third=part' user=alice`,
			want:    `password='[REDACTED]' user=alice`,
			secrets: []string{"first part", "second part", "third=part"},
		},
		{
			name:    "closed double quote with escaped inner quote",
			in:      `token="abc\"def" next=ok`,
			want:    `token="[REDACTED]" next=ok`,
			secrets: []string{"abc", "def"},
		},
		{
			name:    "closed single quote with escaped inner quote",
			in:      `token='abc\'def' next=ok`,
			want:    `token='[REDACTED]' next=ok`,
			secrets: []string{"abc", "def"},
		},
		{
			name:    "closed double quote ending with escaped backslash",
			in:      `token="abc\\" next=ok`,
			want:    `token="[REDACTED]" next=ok`,
			secrets: []string{"abc"},
		},
		{
			name:    "closed double quote with escaped backslash and escaped quote",
			in:      `token="abc\\\"def" next=ok`,
			want:    `token="[REDACTED]" next=ok`,
			secrets: []string{"abc", "def"},
		},
		{
			name:    "unclosed double quote with escaped quote before lf",
			in:      "token=\"abc\\\"def\nnext=ok",
			want:    "token=\"[REDACTED]\nnext=ok",
			secrets: []string{"abc", "def"},
		},
		{
			name: "closed empty double and single quotes",
			in:   `token="" password='' keep=1`,
			want: `token="[REDACTED]" password='[REDACTED]' keep=1`,
		},
		{
			name: "quoted key name error prose preserved",
			in:   "invalid option \"token=\"\nnext line",
			want: "invalid option \"token=\"\nnext line",
		},
		{
			name:    "multiline sibling sensitive keys with mixed quotes",
			in:      "api_key=\"key_one\naccess_token='key_two\r\npasskey=key_three\nkeep=ok",
			want:    "api_key=\"[REDACTED]\naccess_token='[REDACTED]\r\npasskey=[REDACTED]\nkeep=ok",
			secrets: []string{"key_one", "key_two", "key_three"},
		},
		{
			name:    "bare cr splits full-line sensitive headers without swallowing next line",
			in:      "Authorization: Bearer sec_one\rHost: example.com\rAuthorization: raw_sec_two",
			want:    "Authorization: [REDACTED]\rHost: example.com\rAuthorization: [REDACTED]",
			secrets: []string{"sec_one", "raw_sec_two"},
		},
		{
			name:    "inline headers with unclosed quotes terminate at lf and cr",
			in:      "err: Authorization: Digest username=\"bob\rHost: example.com\nerr: Cookie: \"sid=sec_cookie\nerr: X-API-Key: 'sk_live_999\r\nkeep=ok",
			want:    "err: Authorization: [REDACTED]\rHost: example.com\nerr: Cookie: [REDACTED]\nerr: X-API-Key: [REDACTED]\r\nkeep=ok",
			secrets: []string{"bob", "sec_cookie", "sk_live_999"},
		},
		{
			name:    "inline cookie pair with unclosed quote before crlf",
			in:      "err: Cookie: sid=\"sec_cookie\r\nHost: example.com",
			want:    "err: Cookie: [REDACTED]\r\nHost: example.com",
			secrets: []string{"sec_cookie"},
		},
		{
			name:    "unclosed quoted url in error before lf",
			in:      "Get \"https://alice:hunter2@example.com/file?token=sec_tok\nnext line",
			want:    "Get \"https://[REDACTED]@example.com/file?token=[REDACTED]\nnext line",
			secrets: []string{"alice", "hunter2", "sec_tok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redact.Text(tc.in)
			if got != tc.want {
				t.Fatalf("Text(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			if strings.Count(got, "\n") != strings.Count(tc.in, "\n") ||
				strings.Count(got, "\r") != strings.Count(tc.in, "\r") {
				t.Fatalf("Text(%q) altered line breaks: got=%q", tc.in, got)
			}
			assertSecretsAbsent(t, "Text", tc.in, got, tc.secrets...)
			if again := redact.Text(got); again != got {
				t.Fatalf("Text not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}
