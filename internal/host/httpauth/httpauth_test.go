package httpauth

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) NewTimer(time.Duration) ports.Timer {
	return nil
}

func (c *fakeClock) Sleep(context.Context, time.Duration) error {
	return nil
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("解析测试 URL %q 失败: %v", raw, err)
	}
	return u
}

func revealSecret(t *testing.T, box secret.Box) string {
	t.Helper()
	plain, ok := box.Reveal()
	if !ok {
		t.Fatal("secret.Box 未初始化")
	}
	return plain
}

func mustParseCookies(t *testing.T, raw string) []Cookie {
	t.Helper()
	cookies, err := ParseCookies([]byte(raw))
	if err != nil {
		t.Fatalf("ParseCookies 失败: %v", err)
	}
	return cookies
}

func mustParseNetrc(t *testing.T, raw string) []NetrcEntry {
	t.Helper()
	entries, err := ParseNetrc([]byte(raw))
	if err != nil {
		t.Fatalf("ParseNetrc 失败: %v", err)
	}
	return entries
}

func TestParseCookies_NetscapeBasicAndHttpOnly(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw := "\xef\xbb\xbf" + strings.Join([]string{
		"# Netscape HTTP Cookie File",
		"   # indented comment",
		"",
		".Example.COM\tTRUE\t/\tTRUE\t1800000000\tsid\tsecret-sid-1",
		"#HttpOnly_.example.com\tTRUE\t/api\tTRUE\t0\tauth\thttp-only-token",
		"#httponly_example.com\tFALSE\t/exact\tFALSE\t1800000100\temptyval\t",
		"localhost\tFALSE\t/\tFALSE\t0\tlocal_tok\tlocal-v",
		"127.0.0.1\tTRUE\t/\tFALSE\t0\tip4\tv4",
		"[::1]\tTRUE\t/\tFALSE\t0\tip6\tv6",
		".example.com\tTRUE\t/\tTRUE\t1800000200\tsid\tsecret-sid-override",
	}, "\r\n")

	cookies := mustParseCookies(t, raw)
	if len(cookies) != 6 {
		t.Fatalf("期望 6 条去重后的 Cookie，实际 %d", len(cookies))
	}

	// 同 key 后者覆盖前者。
	if cookies[0].Domain != "example.com" || !cookies[0].IncludeSubdomains || cookies[0].Expires != 1800000200 {
		t.Fatalf("首条 Cookie 覆盖结果异常: %s", cookies[0].String())
	}
	if got := revealSecret(t, cookies[0].Value); got != "secret-sid-override" {
		t.Fatalf("sid 值 = %q, 期望 secret-sid-override", got)
	}
	if !cookies[1].HTTPOnly || cookies[1].Path != "/api" || cookies[1].Expires != 0 {
		t.Fatalf("#HttpOnly_ Cookie 解析异常: %s", cookies[1].String())
	}
	if !cookies[2].HTTPOnly || cookies[2].IncludeSubdomains || revealSecret(t, cookies[2].Value) != "" {
		t.Fatalf("小写 #httponly_ 与空值 Cookie 解析异常: %s", cookies[2].String())
	}
	if cookies[3].Domain != "localhost" || cookies[3].IncludeSubdomains {
		t.Fatalf("localhost 精确 Cookie 解析异常: %s", cookies[3].String())
	}
	// IP 字面量强制关闭子域通配。
	if cookies[4].Domain != "127.0.0.1" || cookies[4].IncludeSubdomains {
		t.Fatalf("IPv4 Cookie 必须强制禁止子域通配: %s", cookies[4].String())
	}
	if cookies[5].Domain != "::1" || cookies[5].IncludeSubdomains {
		t.Fatalf("IPv6 Cookie 必须强制禁止子域通配: %s", cookies[5].String())
	}
}

func TestParseCookies_JSONArrayAndWrapper(t *testing.T) {
	defer goleak.VerifyNone(t)

	arrayJSON := `[
		{
			"domain": ".Example.COM",
			"path": "/dl",
			"name": "token",
			"value": "tok-float",
			"secure": true,
			"httpOnly": true,
			"expirationDate": 1800000000.75
		},
		{
			"domain": "hostonly.example.com",
			"name": "ms_cookie",
			"value": "tok-ms",
			"hostOnly": true,
			"expires": 1800000000999
		},
		{
			"domain": ".cdp.example.com",
			"path": "/",
			"name": "cdp_session",
			"value": "tok-cdp",
			"expires": -1
		},
		{
			"domain": "sess.example.com",
			"name": "forced_session",
			"value": "tok-sess",
			"session": true,
			"expirationDate": 1800000500
		},
		{
			"domain": "rfc.example.com",
			"name": "old_rfc",
			"value": "tok-old",
			"expiry": "Thu, 01 Jan 1970 00:00:00 GMT"
		},
		{
			"domain": "127.0.0.1",
			"name": "ip_cookie",
			"value": "tok-ip",
			"hostOnly": false
		}
	]`

	cookies := mustParseCookies(t, arrayJSON)
	if len(cookies) != 6 {
		t.Fatalf("期望 6 条 JSON Cookie，实际 %d", len(cookies))
	}
	if cookies[0].Domain != "example.com" || !cookies[0].IncludeSubdomains || cookies[0].Expires != 1800000000 {
		t.Fatalf("JSON 浮点秒 Cookie 异常: %s", cookies[0].String())
	}
	if cookies[1].Path != "/" || cookies[1].IncludeSubdomains || cookies[1].Expires != 1800000000 {
		t.Fatalf("JSON 毫秒与默认路径 Cookie 异常: %s", cookies[1].String())
	}
	if cookies[2].Expires != 0 || !cookies[2].IncludeSubdomains {
		t.Fatalf("CDP expires=-1 会话 Cookie 异常: %s", cookies[2].String())
	}
	if cookies[3].Expires != 0 {
		t.Fatalf("session=true 应覆盖 expirationDate，实际 Expires=%d", cookies[3].Expires)
	}
	if cookies[4].Expires != 1 {
		t.Fatalf("历史 1970 零点日期应视为已过期(1)而非会话(0)，实际 %d", cookies[4].Expires)
	}
	if cookies[5].Domain != "127.0.0.1" || cookies[5].IncludeSubdomains {
		t.Fatalf("JSON IP Cookie 应强制禁止子域通配: %s", cookies[5].String())
	}

	wrapped := mustParseCookies(t, `{"version": 1, "cookies": [{"domain": "wrap.example.com", "name": "w", "value": "v"}]}`)
	if len(wrapped) != 1 || wrapped[0].Domain != "wrap.example.com" || revealSecret(t, wrapped[0].Value) != "v" {
		t.Fatalf("包装对象解析结果异常: len=%d", len(wrapped))
	}

	emptyCookies := mustParseCookies(t, "   \n# only comment\n  ")
	if len(emptyCookies) != 0 {
		t.Fatalf("空白/纯注释输入应返回空切片，实际 len=%d", len(emptyCookies))
	}
}

func TestParseCookies_SubSecondExpiryNotSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	cookies := mustParseCookies(t, `[
		{"domain": "subsec.example.com", "name": "f_num", "value": "v1", "expirationDate": 0.5},
		{"domain": "subsec.example.com", "name": "f_str", "value": "v2", "expires": "0.25"}
	]`)
	if len(cookies) != 2 || cookies[0].Expires != 1 || cookies[1].Expires != 1 {
		t.Fatalf("(0, 1) 区间正小数过期时间必须归一化为已过期(1)，实际: %d, %d", cookies[0].Expires, cookies[1].Expires)
	}

	store := NewCookieStore(newFakeClock(time.Unix(1_700_000_000, 0)))
	if _, err := store.ImportRuntimeCookies(cookies, ImportModeReplace); err != nil {
		t.Fatalf("ImportRuntimeCookies 失败: %v", err)
	}
	if hdr, ok := store.MatchHeader(mustParseURL(t, "https://subsec.example.com/"), nil); ok || hdr != "" {
		t.Fatalf("已过期的 (0,1) 小数时间戳 Cookie 不得被匹配发送，实际 (%q, %t)", hdr, ok)
	}
	sum := store.Summary()
	if len(sum.Domains) != 1 || sum.Domains[0].ExpiredCount != 2 || sum.Domains[0].SessionCount != 0 {
		t.Fatalf("期望 ExpiredCount=2 且 SessionCount=0，实际: %+v", sum)
	}

	// 按域名清空至空时释放底层切片引用。
	if removed := store.ClearRuntimeCookies("subsec.example.com"); removed != 2 {
		t.Fatalf("按域名清空期望移除 2 条，实际 %d", removed)
	}
	if store.runtimeCookies != nil {
		t.Fatal("按域名清空所有运行时 Cookie 后底层切片应置为 nil")
	}
}

func TestParseCookies_ValidationAndLimits(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 超过 4 MiB 上限。
	oversize := bytes.Repeat([]byte("a"), MaxCookieFileBytes+1)
	if _, err := ParseCookies(oversize); !errors.Is(err, ErrCookieDataTooLarge) || !errors.Is(err, ErrInvalidCookieData) {
		t.Fatalf("超体积输入错误 = %v, 期望 ErrCookieDataTooLarge", err)
	}

	// 超过 16384 条目上限。
	var many strings.Builder
	for i := range MaxCookieEntries + 1 {
		fmt.Fprintf(&many, "example.com\tFALSE\t/\tFALSE\t0\tn%d\tv\n", i)
	}
	if _, err := ParseCookies([]byte(many.String())); !errors.Is(err, ErrTooManyCookies) || !errors.Is(err, ErrInvalidCookieData) {
		t.Fatalf("超条目输入错误 = %v, 期望 ErrTooManyCookies", err)
	}

	secretLeak := "SUPER_SECRET_COOKIE_VAL_999"
	badCases := []struct {
		name string
		data []byte
	}{
		{"NUL 字节", []byte("example.com\tFALSE\t/\tFALSE\t0\tk\t" + secretLeak + "\x00")},
		{"非法 UTF-8", []byte{0xff, 0xfe, 0xfd}},
		{"孤立 CR", []byte("example.com\tFALSE\t/\tFALSE\t0\tk\t" + secretLeak + "\rx")},
		{"列数不足", []byte("example.com\tFALSE\t/\tFALSE\t0\tk")},
		{"非法布尔", []byte("example.com\tMAYBE\t/\tFALSE\t0\tk\tv")},
		{"负过期时间", []byte("example.com\tFALSE\t/\tFALSE\t-1\tk\tv")},
		{"空域名", []byte("\tFALSE\t/\tFALSE\t0\tk\tv")},
		{"单标签通配 com", []byte(".com\tTRUE\t/\tFALSE\t0\tk\tv")},
		{"单标签精确 com", []byte("com\tFALSE\t/\tFALSE\t0\tk\tv")},
		{"localhost 禁止通配", []byte("localhost\tTRUE\t/\tFALSE\t0\tk\tv")},
		{"双前导点", []byte("..example.com\tTRUE\t/\tFALSE\t0\tk\tv")},
		{"尾随点", []byte("example.com.\tFALSE\t/\tFALSE\t0\tk\tv")},
		{"带端口域名", []byte("example.com:8080\tFALSE\t/\tFALSE\t0\tk\tv")},
		{"带 zone IPv6", []byte("[fe80::1%eth0]\tFALSE\t/\tFALSE\t0\tk\tv")},
		{"空路径", []byte("example.com\tFALSE\t\tFALSE\t0\tk\tv")},
		{"非斜杠路径", []byte("example.com\tFALSE\tapi\tFALSE\t0\tk\tv")},
		{"名称含分号", []byte("example.com\tFALSE\t/\tFALSE\t0\ta;b\t" + secretLeak)},
		{"名称含等号", []byte("example.com\tFALSE\t/\tFALSE\t0\ta=b\t" + secretLeak)},
		{"值含分号防注入", []byte("example.com\tFALSE\t/\tFALSE\t0\tk\t" + secretLeak + ";admin=1")},
		{"值含控制符", []byte("example.com\tFALSE\t/\tFALSE\t0\tk\t" + secretLeak + "\x07")},
		{"JSON 缺 cookies 键", []byte(`{"items":[]}`)},
		{"JSON 缺 domain", []byte(`[{"name":"k","value":"` + secretLeak + `"}]`)},
		{"JSON 缺 name", []byte(`[{"domain":"example.com","value":"` + secretLeak + `"}]`)},
		{"JSON 显式非会话负过期", []byte(`[{"domain":"example.com","name":"k","value":"` + secretLeak + `","session":false,"expires":-1}]`)},
		{"JSON 字段类型错误", []byte(`[{"domain":"example.com","name":"k","value":"` + secretLeak + `","secure":"yes"}]`)},
		{"JSON 路径不以斜杠开头", []byte(`[{"domain":"example.com","path":"rel","name":"k","value":"` + secretLeak + `"}]`)},
		{"JSON 单标签域", []byte(`[{"domain":"org","name":"k","value":"` + secretLeak + `"}]`)},
		{"JSON 非法语法", []byte(`[{"domain":"example.com"}] trailing`)},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCookies(tc.data)
			if !errors.Is(err, ErrInvalidCookieData) {
				t.Fatalf("期望 ErrInvalidCookieData，实际 %v", err)
			}
			if strings.Contains(err.Error(), secretLeak) {
				t.Fatalf("错误消息泄漏了明文 Cookie 值: %s", err.Error())
			}
		})
	}
}

func newTestPopulatedCookieStore(t *testing.T, clk *fakeClock) *CookieStore {
	t.Helper()
	store := NewCookieStore(clk)
	fileRaw := strings.Join([]string{
		".example.com\tTRUE\t/\tFALSE\t1700000100\tsid\tfile-root",
		".example.com\tTRUE\t/app/v1\tFALSE\t1700000100\tsid\tfile-deep",
		".example.com\tTRUE\t/app\tTRUE\t0\tsec\tonly-https",
		"example.com\tFALSE\t/\tFALSE\t0\thostonly\troot-only",
		".example.com\tTRUE\t/app/v1\tFALSE\t0\tdeep\tdeep-val",
		"127.0.0.1\tFALSE\t/\tFALSE\t0\tip4\tip4-val",
		"[::1]\tFALSE\t/\tFALSE\t0\tip6\tip6-val",
		"localhost\tFALSE\t/\tFALSE\t0\tloc\tloc-val",
	}, "\n")
	if err := store.ReplaceFileCookies(mustParseCookies(t, fileRaw)); err != nil {
		t.Fatalf("ReplaceFileCookies 失败: %v", err)
	}
	runtimeCookies := mustParseCookies(t, `[
		{"domain": ".example.com", "path": "/", "name": "sid", "value": "runtime-root"},
		{"domain": ".example.com", "path": "/app", "name": "mid", "value": "runtime-mid"}
	]`)
	if n, err := store.ImportRuntimeCookies(runtimeCookies, ImportModeMerge); err != nil || n != 2 {
		t.Fatalf("ImportRuntimeCookies = (%d, %v), 期望 (2, nil)", n, err)
	}
	return store
}

func TestCookieStore_DomainSuffixAndSecurityGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := newTestPopulatedCookieStore(t, newFakeClock(time.Unix(1_700_000_000, 0)))

	// 域名后缀攻击与非 HTTP/HTTPS 协议必须零匹配。
	for _, evil := range []string{
		"https://badexample.com/app/v1",
		"https://not-example.com/app/v1",
		"https://example.com.evil.com/app/v1",
		"http://evil.127.0.0.1/",
		"http://sub.localhost/",
		"ftp://example.com/app/v1",
	} {
		if hdr, ok := store.MatchHeader(mustParseURL(t, evil), nil); ok || hdr != "" {
			t.Fatalf("恶意或非 HTTP URL %s 不应匹配任何 Cookie，实际得到 %q", evil, hdr)
		}
	}

	// Secure 降级拦截：http:// 不得携带 sec=only-https。
	httpGot, ok := store.MatchHeader(mustParseURL(t, "http://sub.example.com/app/v1/resource"), nil)
	if !ok {
		t.Fatal("期望 HTTP 仍匹配非 Secure Cookie")
	}
	if strings.Contains(httpGot, "only-https") || strings.Contains(httpGot, "sec=") {
		t.Fatalf("HTTP 降级请求泄漏了 Secure Cookie: %q", httpGot)
	}
	if httpGot != "deep=deep-val; mid=runtime-mid; sid=runtime-root" {
		t.Fatalf("HTTP 合并结果 = %q", httpGot)
	}
}

func TestCookieStore_PriorityPathIPAndExpiry(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	store := newTestPopulatedCookieStore(t, clk)

	// 1. 合并优先级 显式Header > runtime > file + 路径长度降序拼接。
	got, ok := store.MatchHeader(
		mustParseURL(t, "https://sub.example.com/app/v1/resource"),
		[]string{"deep=explicit-deep; b64=abc==; broken; =noval; bad=a\nb", "extra=1"},
	)
	if !ok {
		t.Fatal("期望命中 HTTPS 子域 Cookie")
	}
	want := "deep=explicit-deep; b64=abc==; extra=1; mid=runtime-mid; sec=only-https; sid=runtime-root"
	if got != want {
		t.Fatalf("HTTPS 合并结果 = %q, 期望 %q", got, want)
	}

	// 2. 路径边界防护：/application、/App、/app%2Fv1 均不得匹配 /app。
	for _, pathCase := range []string{"/application", "/App/v1", "/app%2Fv1"} {
		hdr, _ := store.MatchHeader(mustParseURL(t, "https://example.com"+pathCase), nil)
		if strings.Contains(hdr, "mid=") || strings.Contains(hdr, "sec=") {
			t.Fatalf("路径 %s 错误匹配了 /app Cookie: %q", pathCase, hdr)
		}
		if !strings.Contains(hdr, "hostonly=root-only") {
			t.Fatalf("主域 example.com 路径 %s 应命中 hostonly Cookie: %q", pathCase, hdr)
		}
	}

	// 3. IPv4 / 等价 IPv6 / localhost 精确匹配与无路径 URL 归一化。
	if v4, ok := store.MatchHeader(mustParseURL(t, "http://127.0.0.1:8080"), nil); !ok || v4 != "ip4=ip4-val" {
		t.Fatalf("IPv4 匹配 = (%q, %t)", v4, ok)
	}
	if v6, ok := store.MatchHeader(mustParseURL(t, "http://[0:0:0:0:0:0:0:1]:8080/x"), nil); !ok || v6 != "ip6=ip6-val" {
		t.Fatalf("IPv6 等价地址匹配 = (%q, %t)", v6, ok)
	}
	if loc, ok := store.MatchHeader(mustParseURL(t, "http://LOCALHOST:9000/"), nil); !ok || loc != "loc=loc-val" {
		t.Fatalf("localhost 匹配 = (%q, %t)", loc, ok)
	}

	// 4. 过期边界：清空 runtime 层 sid 后检验 file 层 expires=1700000100。
	store.ClearRuntimeCookies("example.com")
	clk.Advance(100 * time.Second)
	if atBoundary, ok := store.MatchHeader(mustParseURL(t, "https://sub.example.com/app/v1"), nil); !ok || !strings.Contains(atBoundary, "sid=file-deep") {
		t.Fatalf("now == Expires 应仍有效，实际: %q", atBoundary)
	}
	clk.Advance(1 * time.Second)
	afterExpiry, ok := store.MatchHeader(mustParseURL(t, "https://sub.example.com/app/v1"), nil)
	if !ok || strings.Contains(afterExpiry, "sid=") {
		t.Fatalf("now > Expires 后 sid 应被过滤，实际: %q", afterExpiry)
	}
	if !strings.Contains(afterExpiry, "deep=deep-val") || !strings.Contains(afterExpiry, "sec=only-https") {
		t.Fatalf("会话 Cookie 不应过期，实际: %q", afterExpiry)
	}

	// 5. 无 clock 构造器回退系统时钟，且仅含显式 Cookie 时保持显式 Header。
	defaultClockStore := NewCookieStore(nil)
	if hdr, ok := defaultClockStore.MatchHeader(mustParseURL(t, "https://other.test/"), []string{"only=explicit"}); !ok || hdr != "only=explicit" {
		t.Fatalf("仅含显式 Header 匹配 = (%q, %t)", hdr, ok)
	}
}

func TestCookieStore_SummaryAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newFakeClock(time.Unix(1_700_000_200, 0))
	store := NewCookieStore(clk)

	secretFile := "FILE_SECRET_VALUE_XYZ"
	secretRuntime := "RUNTIME_SECRET_VALUE_ABC"
	fileCookies := mustParseCookies(t,
		"#HttpOnly_.example.com\tTRUE\t/\tTRUE\t1700000100\texpired_sid\t"+secretFile+"\n"+
			"alpha.test\tFALSE\t/\tFALSE\t0\ta_tok\t"+secretFile,
	)
	if err := store.ReplaceFileCookies(fileCookies); err != nil {
		t.Fatalf("ReplaceFileCookies 失败: %v", err)
	}
	rtCookies := mustParseCookies(t, `[
		{"domain": "example.com", "name": "rt_sid", "value": "`+secretRuntime+`", "secure": true, "httpOnly": true},
		{"domain": "beta.test", "name": "b_tok", "value": "`+secretRuntime+`"}
	]`)
	if _, err := store.ImportRuntimeCookies(rtCookies, ImportModeMerge); err != nil {
		t.Fatalf("ImportRuntimeCookies 失败: %v", err)
	}

	sum := store.Summary()
	if sum.FileCount != 2 || sum.RuntimeCount != 2 || sum.TotalCount != 4 || len(sum.Domains) != 3 {
		t.Fatalf("Summary 计数异常: %+v", sum)
	}
	if sum.Domains[0].Domain != "alpha.test" || sum.Domains[1].Domain != "beta.test" || sum.Domains[2].Domain != "example.com" {
		t.Fatalf("Summary 域名排序异常: %+v", sum.Domains)
	}
	exSum := sum.Domains[2]
	if exSum.Count != 2 || exSum.ExpiredCount != 1 || exSum.SessionCount != 1 || exSum.SecureCount != 2 || exSum.HTTPOnlyCount != 2 {
		t.Fatalf("example.com 摘要统计异常: %+v", exSum)
	}
	if !slices.Equal(exSum.Sources, []string{"file", "runtime"}) || !slices.Equal(exSum.Names, []string{"expired_sid", "rt_sid"}) {
		t.Fatalf("example.com Sources/Names 异常: %+v", exSum)
	}

	encodedSum, err := jsonv2.Marshal(sum)
	if err != nil {
		t.Fatalf("序列化 Summary 失败: %v", err)
	}
	for _, secretVal := range []string{secretFile, secretRuntime} {
		if bytes.Contains(encodedSum, []byte(secretVal)) {
			t.Fatalf("Summary JSON 泄漏了明文 Cookie 值 %q: %s", secretVal, string(encodedSum))
		}
	}
	if strings.Contains(fileCookies[0].String(), secretFile) || strings.Contains(fileCookies[0].GoString(), secretFile) {
		t.Fatalf("Cookie.String/GoString 泄漏了明文值: %s", fileCookies[0].String())
	}
}

func TestCookieStore_MergeReplaceClearAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := NewCookieStore(newFakeClock(time.Unix(1_700_000_000, 0)))
	fileC := mustParseCookies(t, "alpha.test\tFALSE\t/\tFALSE\t0\ta\tfile-v")
	if err := store.ReplaceFileCookies(fileC); err != nil {
		t.Fatalf("ReplaceFileCookies 失败: %v", err)
	}

	rt1 := mustParseCookies(t, `[
		{"domain": "example.com", "name": "sid", "value": "v1"},
		{"domain": "beta.test", "name": "b", "value": "vb"}
	]`)
	rt2 := mustParseCookies(t, `[{"domain": "example.com", "name": "sid", "value": "v2"}]`)
	if n, err := store.ImportRuntimeCookies(rt1, ImportModeMerge); err != nil || n != 2 {
		t.Fatalf("首次 Merge = (%d, %v)", n, err)
	}
	if n, err := store.ImportRuntimeCookies(rt2, ImportModeMerge); err != nil || n != 1 {
		t.Fatalf("二次 Merge = (%d, %v)", n, err)
	}
	if got, ok := store.MatchHeader(mustParseURL(t, "https://example.com/"), nil); !ok || got != "sid=v2" {
		t.Fatalf("Merge 覆盖结果 = (%q, %t)", got, ok)
	}

	// 清空文件层不影响运行时层；按域清理不影响其他域。
	if err := store.ReplaceFileCookies(nil); err != nil {
		t.Fatalf("清空文件层失败: %v", err)
	}
	if store.Summary().RuntimeCount != 2 {
		t.Fatalf("清空文件层不应影响运行时层")
	}
	if removed := store.ClearRuntimeCookies(".EXAMPLE.COM"); removed != 1 {
		t.Fatalf("按域清理期望 1，实际 %d", removed)
	}
	if n, err := store.ImportRuntimeCookies(rt2, ImportModeReplace); err != nil || n != 1 {
		t.Fatalf("Replace = (%d, %v)", n, err)
	}
	if removed := store.ClearRuntimeCookies(""); removed != 1 || store.Summary().TotalCount != 0 {
		t.Fatalf("全量清空异常: removed=%d total=%d", removed, store.Summary().TotalCount)
	}

	// 手工传入未初始化 secret.Box 必须被原子拒绝。
	badCookie := []Cookie{{Domain: "example.com", Path: "/", Name: "k", Value: secret.None()}}
	if err := store.ReplaceFileCookies(badCookie); !errors.Is(err, ErrInvalidCookieData) {
		t.Fatalf("未初始化 Box 期望 ErrInvalidCookieData，实际 %v", err)
	}
}

func TestCookieStore_MergeOverflowAtomicAndImportMode(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := NewCookieStore(newFakeClock(time.Unix(1_700_000_000, 0)))
	rt := mustParseCookies(t, `[{"domain": "example.com", "name": "sid", "value": "v2"}]`)

	if _, err := store.ImportRuntimeCookies(rt, ImportModeInvalid); !errors.Is(err, ErrInvalidImportMode) {
		t.Fatalf("非法 ImportMode 期望 ErrInvalidImportMode，实际 %v", err)
	}
	if m, err := ParseImportMode(" MERGE "); err != nil || m != ImportModeMerge || !m.IsValid() || m.String() != "merge" {
		t.Fatalf("ParseImportMode(merge) = (%v, %v)", m, err)
	}
	if m, err := ParseImportMode("replace"); err != nil || m != ImportModeReplace || m.String() != "replace" {
		t.Fatalf("ParseImportMode(replace) = (%v, %v)", m, err)
	}
	if _, err := ParseImportMode("unknown"); !errors.Is(err, ErrInvalidImportMode) {
		t.Fatalf("未知 ImportMode 期望 ErrInvalidImportMode，实际 %v", err)
	}

	// Merge 合并超过 MaxCookieEntries 时原子拒绝且保留原有数据。
	batch1 := make([]Cookie, MaxCookieEntries)
	for i := range MaxCookieEntries {
		batch1[i] = Cookie{Domain: "limit.test", Path: "/", Name: fmt.Sprintf("k%d", i), Value: secret.New("v")}
	}
	if n, err := store.ImportRuntimeCookies(batch1, ImportModeReplace); err != nil || n != MaxCookieEntries {
		t.Fatalf("满上限 Replace = (%d, %v)", n, err)
	}
	extra := []Cookie{{Domain: "limit.test", Path: "/", Name: "overflow", Value: secret.New("v")}}
	if _, err := store.ImportRuntimeCookies(extra, ImportModeMerge); !errors.Is(err, ErrTooManyCookies) {
		t.Fatalf("合并超上限期望 ErrTooManyCookies，实际 %v", err)
	}
	if store.Summary().RuntimeCount != MaxCookieEntries {
		t.Fatalf("合并超上限拒绝后应保留原有 %d 条记录", MaxCookieEntries)
	}
}

func TestCookieStore_ZeroAndNilFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroStore CookieStore
	var nilStore *CookieStore
	for _, st := range []*CookieStore{&zeroStore, nilStore} {
		if st.IsValid() {
			t.Fatal("未初始化 CookieStore.IsValid() 必须为 false")
		}
		if err := st.ReplaceFileCookies(nil); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("未初始化 ReplaceFileCookies 期望 ErrInvalidStore，实际 %v", err)
		}
		if _, err := st.ImportRuntimeCookies(nil, ImportModeMerge); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("未初始化 ImportRuntimeCookies 期望 ErrInvalidStore，实际 %v", err)
		}
		if n := st.ClearRuntimeCookies(""); n != 0 {
			t.Fatalf("未初始化 ClearRuntimeCookies = %d, 期望 0", n)
		}
		if sum := st.Summary(); sum.TotalCount != 0 || len(sum.Domains) != 0 {
			t.Fatalf("未初始化 Summary 应为空: %+v", sum)
		}
		if hdr, ok := st.MatchHeader(mustParseURL(t, "https://example.com/"), []string{"a=1"}); ok || hdr != "" {
			t.Fatalf("未初始化 MatchHeader 应 fail-closed 返回空，实际 (%q, %t)", hdr, ok)
		}
	}
}

func TestParseNetrcAndStoreLookup(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw := "\xef\xbb\xbf" + strings.Join([]string{
		"# 全局注释",
		"machine Example.COM.:8443",
		"  login alice # 行尾注释",
		"  password p@ss#notcomment",
		"  account acct-1",
		"  macdef init",
		"    machine fake.should.ignore login evil password nope",
		"    prompt off",
		"",
		"machine [2001:DB8::1]:443 login v6user password \"space \\\"quote\\\" \\\\slash\"",
		"machine empty.example.com macdef onlymacro",
		"  noop",
		"",
		"machine example.com login shadow-duplicate password duplicate-pass",
		"machine nopass.example.com login onlyuser",
		"machine emptypass.example.com login emptyuser password \"\"",
		"default",
		"  login fallback-user",
		"  password fallback-secret",
		"  macdef tailmacro",
		"    eof-without-blank-line",
	}, "\r\n")

	entries := mustParseNetrc(t, raw)
	if len(entries) != 7 {
		t.Fatalf("期望 7 条原始 .netrc 条目，实际 %d", len(entries))
	}
	if strings.Contains(entries[0].String(), "p@ss#notcomment") || strings.Contains(entries[0].GoString(), "p@ss#notcomment") {
		t.Fatalf("NetrcEntry.String/GoString 泄漏了明文密码: %s", entries[0].String())
	}

	store := NewNetrcStore()
	if err := store.Replace(entries); err != nil {
		t.Fatalf("NetrcStore.Replace 失败: %v", err)
	}
	if store.Len() != 5 {
		t.Fatalf("NetrcStore.Len() = %d, 期望 5", store.Len())
	}

	// macdef 内部伪造的 machine 绝不可进入索引。
	if _, _, _, ok := store.Lookup("fake.should.ignore", false); ok {
		t.Fatal("macdef 宏体内的内容不应被解析为 machine 条目")
	}

	// 精确匹配与主机标准化（端口、大小写、尾点）+ 首次条目优先。
	for _, host := range []string{"example.com", "EXAMPLE.COM:443", "Example.COM.", "example.com.:8080"} {
		login, pass, isDef, ok := store.Lookup(host, false)
		if !ok || isDef || login != "alice" || revealSecret(t, pass) != "p@ss#notcomment" {
			t.Fatalf("Lookup(%q, false) 异常: login=%q isDef=%t ok=%t", host, login, isDef, ok)
		}
	}

	// IPv6 方括号、端口、压缩等价标准化 + 双引号转义密码。
	for _, host := range []string{"[2001:db8::1]", "[2001:DB8:0:0::1]:8443", "2001:db8::1"} {
		login, pass, isDef, ok := store.Lookup(host, false)
		if !ok || isDef || login != "v6user" || revealSecret(t, pass) != `space "quote" \slash` {
			t.Fatalf("Lookup(%q, false) IPv6 异常: login=%q isDef=%t ok=%t", host, login, isDef, ok)
		}
	}

	// 无密码与空双引号密码区分。
	if login, pass, _, ok := store.Lookup("nopass.example.com", false); !ok || login != "onlyuser" || pass.IsValid() {
		t.Fatalf("无密码条目查询异常: login=%q valid=%t ok=%t", login, pass.IsValid(), ok)
	}
	if login, pass, _, ok := store.Lookup("emptypass.example.com", false); !ok || login != "emptyuser" || !pass.IsValid() || revealSecret(t, pass) != "" {
		t.Fatalf("空密码条目查询异常: login=%q valid=%t ok=%t", login, pass.IsValid(), ok)
	}
}

func TestNetrcStore_DefaultPolicyClearAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := NewNetrcStore()
	entries := mustParseNetrc(t, "machine empty.example.com macdef m\n  noop\n\ndefault login g password gp\n")
	if err := store.Replace(entries); err != nil {
		t.Fatalf("Replace 失败: %v", err)
	}

	if _, _, _, ok := store.Lookup("empty.example.com", false); ok {
		t.Fatal("仅含 macdef 的空块在 allowDefault=false 时不应命中")
	}
	if _, _, _, ok := store.Lookup("unknown.example.org", false); ok {
		t.Fatal("未知主机在 allowDefault=false 时严禁回退 default")
	}
	login, pass, isDef, ok := store.Lookup("unknown.example.org:8080", true)
	if !ok || !isDef || login != "g" || revealSecret(t, pass) != "gp" {
		t.Fatalf("allowDefault=true 回退 default 失败: login=%q isDef=%t ok=%t", login, isDef, ok)
	}

	for _, badHost := range []string{"", "   ", "bad host", "example.com:99999", "example.com:", "[::1", "[fe80::1%eth0]"} {
		if _, _, _, ok := store.Lookup(badHost, true); ok {
			t.Fatalf("非法主机 %q 必须返回 ok=false", badHost)
		}
	}

	// 非法手工条目必须被 Replace 原子拒绝，原有数据保持不变。
	if err := store.Replace([]NetrcEntry{{IsDefault: true, Machine: "conflict.example.com", Login: "u"}}); !errors.Is(err, ErrInvalidNetrcData) {
		t.Fatalf("冲突 default 条目期望 ErrInvalidNetrcData，实际 %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("非法 Replace 拒绝后应保留原有条目，实际 Len=%d", store.Len())
	}

	store.Clear()
	if store.Len() != 0 {
		t.Fatalf("Clear 后 Len() = %d, 期望 0", store.Len())
	}
	if _, _, _, ok := store.Lookup("unknown.example.org", true); ok {
		t.Fatal("Clear 后不应再命中任何条目")
	}

	var zeroStore NetrcStore
	var nilStore *NetrcStore
	for _, st := range []*NetrcStore{&zeroStore, nilStore} {
		if st.IsValid() {
			t.Fatal("未初始化 NetrcStore.IsValid() 必须为 false")
		}
		if err := st.Replace(entries); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("未初始化 Replace 期望 ErrInvalidStore，实际 %v", err)
		}
		st.Clear()
		if st.Len() != 0 {
			t.Fatalf("未初始化 Len() = %d, 期望 0", st.Len())
		}
		if _, _, _, ok := st.Lookup("example.com", true); ok {
			t.Fatal("未初始化 Lookup 必须返回 false")
		}
	}
}

func TestParseNetrc_ValidationAndLimits(t *testing.T) {
	defer goleak.VerifyNone(t)

	oversize := bytes.Repeat([]byte(" "), MaxNetrcFileBytes+1)
	if _, err := ParseNetrc(oversize); !errors.Is(err, ErrNetrcDataTooLarge) || !errors.Is(err, ErrInvalidNetrcData) {
		t.Fatalf("超体积 .netrc 错误 = %v, 期望 ErrNetrcDataTooLarge", err)
	}

	var many strings.Builder
	for i := range MaxNetrcEntries + 1 {
		fmt.Fprintf(&many, "machine h%d.example.com login u password p\n", i)
	}
	if _, err := ParseNetrc([]byte(many.String())); !errors.Is(err, ErrTooManyNetrcEntries) || !errors.Is(err, ErrInvalidNetrcData) {
		t.Fatalf("超条目 .netrc 错误 = %v, 期望 ErrTooManyNetrcEntries", err)
	}

	secretPass := "SUPER_SECRET_NETRC_PASS_777"
	badCases := []struct {
		name string
		data []byte
	}{
		{"NUL 字节", []byte("machine example.com login u password " + secretPass + "\x00")},
		{"非法 UTF-8", []byte{0xff, 0xfe}},
		{"未知关键字", []byte("foobar example.com login u password " + secretPass)},
		{"关键字加引号", []byte(`"machine" example.com login u password ` + secretPass)},
		{"login 位于 machine 之前", []byte("login alice password " + secretPass)},
		{"password 位于 machine 之前", []byte("password " + secretPass)},
		{"account 位于 machine 之前", []byte("account acct1")},
		{"machine 缺少值", []byte("machine")},
		{"login 缺少值", []byte("machine example.com login")},
		{"password 缺少值", []byte("machine example.com login u password")},
		{"未闭合引号", []byte("machine example.com login u password \"" + secretPass)},
		{"跨行未闭合引号", []byte("machine example.com login u password \"" + secretPass + "\nnext")},
		{"未闭合转义", []byte("machine example.com login u password \"" + secretPass + "\\")},
		{"非法主机名", []byte("machine bad..host login u password " + secretPass)},
		{"macdef 缺少宏名", []byte("machine example.com\nmacdef\nbody\n\n")},
		{"引号内控制字符", []byte("machine example.com login u password \"" + secretPass + "\x07\"")},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseNetrc(tc.data)
			if !errors.Is(err, ErrInvalidNetrcData) {
				t.Fatalf("期望 ErrInvalidNetrcData，实际 %v", err)
			}
			if strings.Contains(err.Error(), secretPass) {
				t.Fatalf("错误消息泄漏了明文密码: %s", err.Error())
			}
		})
	}
}

func runStoreWriterLoop(cs *CookieStore, ns *NetrcStore, c1, c2 []Cookie, n1 []NetrcEntry) error {
	for range 50 {
		if err := cs.ReplaceFileCookies(c1); err != nil {
			return err
		}
		if _, err := cs.ImportRuntimeCookies(c2, ImportModeMerge); err != nil {
			return err
		}
		_ = cs.ClearRuntimeCookies("example.com")
		if err := ns.Replace(n1); err != nil {
			return err
		}
	}
	return nil
}

func runStoreReaderLoop(cs *CookieStore, ns *NetrcStore, target *url.URL) error {
	for range 50 {
		_, _ = cs.MatchHeader(target, []string{"explicit=1"})
		_ = cs.Summary()
		_, _, _, _ = ns.Lookup("EXAMPLE.COM:443", true)
		_ = ns.Len()
	}
	return nil
}

func TestStores_ConcurrentAccessRaceFree(t *testing.T) {
	defer goleak.VerifyNone(t)

	cookieStore := NewCookieStore(newFakeClock(time.Unix(1_700_000_000, 0)))
	netrcStore := NewNetrcStore()
	c1 := mustParseCookies(t, ".example.com\tTRUE\t/\tTRUE\t0\tsid\tv1")
	c2 := mustParseCookies(t, `[{"domain": "example.com", "name": "rt", "value": "v2", "secure": true}]`)
	n1 := mustParseNetrc(t, "machine example.com login alice password p1\ndefault login g password p2\n")
	target := mustParseURL(t, "https://sub.example.com/path")

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 4 {
			if err := n.Go(func(context.Context) error {
				return runStoreWriterLoop(cookieStore, netrcStore, c1, c2, n1)
			}); err != nil {
				return err
			}
			if err := n.Go(func(context.Context) error {
				return runStoreReaderLoop(cookieStore, netrcStore, target)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("并发读写压测失败: %v", err)
	}
}
