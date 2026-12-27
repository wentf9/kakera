package aria2rpc

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
)

const sampleMetalinkV4Single = `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="dist/app-1.0.tar.gz">
    <size>4096</size>
    <hash type="sha-256">e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855</hash>
    <url priority="20">https://mirror2.example.com/app-1.0.tar.gz</url>
    <url priority="5">https://mirror1.example.com/app-1.0.tar.gz</url>
  </file>
</metalink>`

const sampleMetalinkV4Multi = `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="alpha.bin">
    <hash type="sha-256">0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef</hash>
    <url priority="10">https://cdn1.example.com/alpha.bin</url>
    <url priority="1">https://cdn0.example.com/alpha.bin</url>
  </file>
  <file name="sub/beta.bin">
    <hash type="sha-1">0123456789abcdef0123456789abcdef01234567</hash>
    <url priority="1">https://cdn0.example.com/beta.bin</url>
  </file>
</metalink>`

const sampleMetalinkV3 = `<?xml version="1.0" encoding="UTF-8"?>
<metalink version="3.0" xmlns="http://www.metalinker.org/">
  <files>
    <file name="legacy.iso">
      <verification>
        <hash type="sha256">aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</hash>
      </verification>
      <resources>
        <url type="http" preference="50">https://slow.example.com/legacy.iso</url>
        <url type="http" preference="100">https://fast.example.com/legacy.iso</url>
      </resources>
    </file>
  </files>
</metalink>`

func TestRPC_AddMetalink_V4V3OptionsPositionAndPause(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	seedGID := fb.seedTask(t, task.Task{Name: "existing.bin", State: task.StatePending})

	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	// 多文件 Metalink v4 + position=0 + pause=true + dir 选项，验证返回多 GID 且队列顺序递进。
	multiB64 := base64.StdEncoding.EncodeToString([]byte(sampleMetalinkV4Multi))
	params := fmt.Sprintf(`[%q,{"dir":"/custom/meta","pause":"true"},0]`, multiB64)
	gids := mustCallRPCOK[[]string](t, h, "aria2.addMetalink", params)
	if len(gids) != 2 {
		t.Fatalf("addMetalink multi returned %d gids, want 2 (%v)", len(gids), gids)
	}

	g0, _ := task.ParseGID(gids[0])
	g1, _ := task.ParseGID(gids[1])
	t0, err := fb.GetTask(context.Background(), g0)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", gids[0], err)
	}
	t1, err := fb.GetTask(context.Background(), g1)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", gids[1], err)
	}
	if t0.State != task.StatePaused || t1.State != task.StatePaused {
		t.Fatalf("states = (%s, %s), want both paused", t0.State, t1.State)
	}
	if t0.TargetDir.Raw() != "/custom/meta" || t1.TargetDir.Raw() != "/custom/meta" {
		t.Fatalf("dirs = (%q, %q), want /custom/meta", t0.TargetDir.Raw(), t1.TargetDir.Raw())
	}
	if !slices.Equal(t0.URIs, []string{"https://cdn0.example.com/alpha.bin", "https://cdn1.example.com/alpha.bin"}) {
		t.Fatalf("t0 URIs priority order unexpected: %v", t0.URIs)
	}
	if got := t0.Options.Out.OrElse(""); got != "alpha.bin" {
		t.Fatalf("t0 out = %q, want alpha.bin", got)
	}
	if got := t1.Options.Out.OrElse(""); got != "sub/beta.bin" {
		t.Fatalf("t1 out = %q, want sub/beta.bin", got)
	}
	if cs, ok := t0.Options.Checksum.Get(); !ok || cs.String() != "sha-256=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("t0 checksum = %v (%v), want sha-256", cs, ok)
	}
	if !slices.Equal(fb.waitingOrder, []task.GID{g0, g1, seedGID}) {
		t.Fatalf("waitingOrder = %v, want [%s %s %s]", fb.waitingOrder, g0, g1, seedGID)
	}

	// 验证 select-file 仅选中第 2 个文件。
	selGids := mustCallRPCOK[[]string](t, h, "aria2.addMetalink", fmt.Sprintf(`[%q,{"select-file":"2"}]`, multiB64))
	if len(selGids) != 1 {
		t.Fatalf("select-file=2 returned %v, want 1 gid", selGids)
	}
	gSel, _ := task.ParseGID(selGids[0])
	tSel, _ := fb.GetTask(context.Background(), gSel)
	if got := tSel.Options.Out.OrElse(""); got != "sub/beta.bin" {
		t.Fatalf("selected file out = %q, want sub/beta.bin", got)
	}

	// 验证 Metalink v3（含换行的 base64 与 preference 排序）。
	v3B64 := base64.StdEncoding.EncodeToString([]byte(sampleMetalinkV3))
	v3WithNL := v3B64[:12] + "\r\n" + v3B64[12:]
	v3Gids := mustCallRPCOK[[]string](t, h, "aria2.addMetalink", fmt.Sprintf(`[%q]`, v3WithNL))
	if len(v3Gids) != 1 {
		t.Fatalf("v3 returned %v, want 1 gid", v3Gids)
	}
	gV3, _ := task.ParseGID(v3Gids[0])
	tV3, _ := fb.GetTask(context.Background(), gV3)
	if !slices.Equal(tV3.URIs, []string{"https://fast.example.com/legacy.iso", "https://slow.example.com/legacy.iso"}) {
		t.Fatalf("v3 URIs order = %v", tV3.URIs)
	}
	if cs, ok := tV3.Options.Checksum.Get(); !ok || cs.String() != "sha-256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("v3 checksum = %v (%v)", cs, ok)
	}
}

func TestRPC_AddMetalink_ValidationAuthAndMulticall(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		Secret:       secret.New("ml-secret"),
		MaxBodyBytes: 4096,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	validB64 := base64.StdEncoding.EncodeToString([]byte(sampleMetalinkV4Single))
	xxeXML := `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="a"><url>https://example.com/a</url></file></metalink>`
	xxeB64 := base64.StdEncoding.EncodeToString([]byte(xxeXML))
	traversalXML := `<?xml version="1.0"?><metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="../escape.bin"><url>https://example.com/a</url></file></metalink>`
	traversalB64 := base64.StdEncoding.EncodeToString([]byte(traversalXML))
	oversizedB64 := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("A", 5000)))

	cases := []struct {
		name     string
		body     string
		wantHTTP int
		wantCode int
	}{
		{
			name:     "missing_token",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":"aria2.addMetalink","params":[%q]}`, validB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeAria2Unauthorized,
		},
		{
			name:     "wrong_token",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"2","method":"aria2.addMetalink","params":["token:wrong",%q]}`, validB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeAria2Unauthorized,
		},
		{
			name:     "zero_params",
			body:     `{"jsonrpc":"2.0","id":"3","method":"aria2.addMetalink","params":["token:ml-secret"]}`,
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeInvalidParams,
		},
		{
			name:     "too_many_params",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"4","method":"aria2.addMetalink","params":["token:ml-secret",%q,{},0,1]}`, validB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeInvalidParams,
		},
		{
			name:     "empty_payload",
			body:     `{"jsonrpc":"2.0","id":"5","method":"aria2.addMetalink","params":["token:ml-secret",""]}`,
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeInvalidParams,
		},
		{
			name:     "invalid_base64",
			body:     `{"jsonrpc":"2.0","id":"6","method":"aria2.addMetalink","params":["token:ml-secret","!!!not-base64!!!"]}`,
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeInvalidParams,
		},
		{
			name:     "negative_position",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"7","method":"aria2.addMetalink","params":["token:ml-secret",%q,null,-1]}`, validB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeInvalidParams,
		},
		{
			name:     "xxe_rejected",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"8","method":"aria2.addMetalink","params":["token:ml-secret",%q]}`, xxeB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeAria2InvalidOption,
		},
		{
			name:     "path_traversal_rejected",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"9","method":"aria2.addMetalink","params":["token:ml-secret",%q]}`, traversalB64),
			wantHTTP: http.StatusBadRequest,
			wantCode: CodeAria2InvalidOption,
		},
		{
			name:     "oversized_body_rejected",
			body:     fmt.Sprintf(`{"jsonrpc":"2.0","id":"10","method":"aria2.addMetalink","params":["token:ml-secret",%q]}`, oversizedB64),
			wantHTTP: http.StatusRequestEntityTooLarge,
			wantCode: CodeInvalidRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postJSONRPC(t, h, tc.body)
			if rec.Code != tc.wantHTTP {
				t.Fatalf("HTTP status = %d, want %d (body=%s)", rec.Code, tc.wantHTTP, rec.Body.String())
			}
			_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
			if rpcErr.Code != tc.wantCode {
				t.Fatalf("RPC code = %d, want %d (msg=%q)", rpcErr.Code, tc.wantCode, rpcErr.Message)
			}
		})
	}

	// 验证带正确 token 与 system.multicall 路径均正常工作。
	mcBody := fmt.Sprintf(`{
		"jsonrpc":"2.0",
		"id":"mc-ml",
		"method":"system.multicall",
		"params":["token:ml-secret",[
			{"methodName":"aria2.addMetalink","params":[%q,{"check-certificate":"false"},0]}
		]]
	}`, validB64)
	rec := postJSONRPC(t, h, mcBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("multicall HTTP = %d, body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Result [][][]string `json:"result"`
	}
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal multicall result: %v (%s)", err, rec.Body.String())
	}
	if len(env.Result) != 1 || len(env.Result[0]) != 1 || len(env.Result[0][0]) != 1 {
		t.Fatalf("unexpected multicall result: %+v", env.Result)
	}
}
