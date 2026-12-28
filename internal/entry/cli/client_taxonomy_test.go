package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

type recordedTaxonomyReq struct {
	Method  string
	RawPath string
	Path    string
	Query   string
	Body    string
	Auth    string
}

func TestAPIClient_TaxonomyMethodsAndListFilters(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu   sync.Mutex
		reqs []recordedTaxonomyReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedTaxonomyReq{
			Method:  r.Method,
			RawPath: r.URL.EscapedPath(),
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Body:    string(bodyBytes),
			Auth:    r.Header.Get("Authorization"),
		})
		mu.Unlock()
		serveMockTaxonomyAPI(w, r)
	}))
	defer srv.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    srv.URL,
		Token:      "tok-taxonomy",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	assertClientCategoriesWire(t, ctx, client)
	assertClientTagsAndTaskMutationsWire(t, ctx, client)
	assertClientListTasksTaxonomyWire(t, ctx, client)

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) < 16 {
		t.Fatalf("expected >= 16 API calls, got %d", len(reqs))
	}
	for _, r := range reqs {
		if r.Auth != "Bearer tok-taxonomy" {
			t.Fatalf("missing bearer auth on %s %s: %q", r.Method, r.RawPath, r.Auth)
		}
	}
	assertRecordedPaths(t, reqs)
}

func serveMockTaxonomyAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/categories":
		_, _ = w.Write([]byte(`{"items":[{"name":"movies/4k","options":{"dir":"movies/4k","proxy_override":"http://[REDACTED]@proxy.local:8080"},"task_count":1}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/categories":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"movies/sci fi","options":{"dir":"movies/sci fi","proxy_override":"http://[REDACTED]@proxy.local:8080"},"task_count":0}`))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/categories/") && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{"status":"ok","affected_tasks":2}`))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/categories/"):
		_, _ = w.Write([]byte(`{"name":"movies/4k","options":{"dir":"movies/4k","proxy_override":"http://[REDACTED]@proxy.local:8080"},"task_count":1}`))
	case r.URL.Path == "/kakera/api/v1/tags":
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"items":[{"name":"4k","task_count":1}]}`))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tags/") && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{"status":"ok","affected_tasks":3}`))
	case r.URL.Path == "/kakera/api/v1/tasks":
		_, _ = w.Write([]byte(`{"total":1,"items":[{"id":"0123456789abcdef","protocol":"http","state":"active",` +
			`"name":"film.mkv","category":"movies/4k","tags":["4k","hdr"],"uris":["https://cdn.example/film.mkv"],` +
			`"progress":{"total_length":1024,"completed_length":512,"uploaded_length":0},` +
			`"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}]}`))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/"):
		_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"paused","name":"film.mkv",` +
			`"category":"movies/4k","tags":["4k"],"uris":[],` +
			`"progress":{"total_length":0,"completed_length":0,"uploaded_length":0},` +
			`"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func assertClientCategoriesWire(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	list, err := client.ListCategories(ctx)
	if err != nil || len(list.Items) != 1 || list.Items[0].Name != "movies/4k" || list.Items[0].Options.Dir.OrElse("") != "movies/4k" {
		t.Fatalf("ListCategories = (%+v, %v)", list, err)
	}
	if got := list.Items[0].Options.ProxyOverride.OrElse(""); got != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("ListCategories ProxyOverride = %q, want redacted proxy URL", got)
	}
	var detailBuf bytes.Buffer
	if err := cli.RenderCategoryDetail(&detailBuf, list.Items[0], termstyle.NewStyler(false)); err != nil {
		t.Fatalf("RenderCategoryDetail(redacted proxy): %v", err)
	}
	if !strings.Contains(detailBuf.String(), "http://[REDACTED]@proxy.local:8080") {
		t.Fatalf("RenderCategoryDetail missing redacted proxy: %q", detailBuf.String())
	}
	if _, err := cli.ParseArgs([]string{"category", "add", "movies", "--proxy-override", "http://[REDACTED]@proxy.local:8080"}); !errors.Is(err, cli.ErrInvalidFlag) {
		t.Fatalf("category add --proxy-override [REDACTED] err = %v, want ErrInvalidFlag", err)
	}
	created, err := client.CreateCategory(ctx, cli.UpsertCategoryRequest{
		Name:    "movies/sci fi",
		Options: option.CategoryOptions{Dir: algebraic.Some("movies/sci fi")},
	})
	if err != nil || created.Name != "movies/sci fi" {
		t.Fatalf("CreateCategory = (%+v, %v)", created, err)
	}
	if _, err := client.GetCategory(ctx, "movies/sci fi"); err != nil {
		t.Fatalf("GetCategory: %v", err)
	}
	if _, err := client.UpdateCategory(ctx, "movies/4k", cli.UpsertCategoryRequest{
		Options: option.CategoryOptions{Dir: algebraic.Some("movies/sci fi")},
	}); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	if _, err := client.UpdateCategory(ctx, "movies/4k", cli.UpsertCategoryRequest{}); err != nil {
		t.Fatalf("UpdateCategory(empty options): %v", err)
	}
	if _, err := client.PatchCategory(ctx, "movies/4k", cli.PatchCategoryRequest{
		Options: option.CategoryOptionsPatch{Dir: algebraic.ClearPatch[string]()},
	}); err != nil {
		t.Fatalf("PatchCategory: %v", err)
	}
	del, err := client.DeleteCategory(ctx, "movies/4k")
	if err != nil || del.AffectedTasks != 2 {
		t.Fatalf("DeleteCategory = (%+v, %v)", del, err)
	}
}

func assertClientTagsAndTaskMutationsWire(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	const taskID = "0123456789abcdef"
	if tags, err := client.ListTags(ctx); err != nil || len(tags.Items) != 1 {
		t.Fatalf("ListTags = (%+v, %v)", tags, err)
	}
	if created, err := client.CreateTags(ctx, []string{"hdr", "4k", "4k"}); err != nil || len(created.Items) != 1 {
		t.Fatalf("CreateTags = (%+v, %v)", created, err)
	}
	if del, err := client.DeleteTag(ctx, "lang/en"); err != nil || del.AffectedTasks != 3 {
		t.Fatalf("DeleteTag = (%+v, %v)", del, err)
	}
	if _, err := client.SetTaskCategory(ctx, taskID, algebraic.Some("movies/4k")); err != nil {
		t.Fatalf("SetTaskCategory(assign): %v", err)
	}
	if _, err := client.SetTaskCategory(ctx, taskID, algebraic.None[string]()); err != nil {
		t.Fatalf("SetTaskCategory(clear): %v", err)
	}
	if _, err := client.SetTaskTags(ctx, taskID, nil); err != nil {
		t.Fatalf("SetTaskTags(clear): %v", err)
	}
	if _, err := client.AddTaskTags(ctx, taskID, []string{"4k", "hdr"}); err != nil {
		t.Fatalf("AddTaskTags: %v", err)
	}
	if _, err := client.RemoveTaskTags(ctx, taskID, []string{"hdr"}); err != nil {
		t.Fatalf("RemoveTaskTags: %v", err)
	}
}

func assertClientListTasksTaxonomyWire(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	if _, err := client.ListTasks(ctx, cli.ListTasksFilter{Category: "movies/4k", Tags: []string{"hdr", "4k"}}); err != nil {
		t.Fatalf("ListTasks(cat+tags): %v", err)
	}
	if _, err := client.ListTasks(ctx, cli.ListTasksFilter{Uncategorized: true, Untagged: true}); err != nil {
		t.Fatalf("ListTasks(uncat+untagged): %v", err)
	}
}

func assertRecordedPaths(t *testing.T, reqs []recordedTaxonomyReq) {
	t.Helper()
	hasPath := func(method, rawPath string) bool {
		return slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
			return r.Method == method && r.RawPath == rawPath
		})
	}
	if !hasPath(http.MethodGet, "/kakera/api/v1/categories/movies/sci%20fi") {
		t.Fatalf("expected segment-escaped category path /kakera/api/v1/categories/movies/sci%%20fi in %+v", reqs)
	}
	if !hasPath(http.MethodDelete, "/kakera/api/v1/tags/lang%2Fen") {
		t.Fatalf("expected escaped tag path /kakera/api/v1/tags/lang%%2Fen in %+v", reqs)
	}
	hasEmptyPutOptions := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Method == http.MethodPut && r.Path == "/kakera/api/v1/categories/movies/4k" && r.Body == `{"options":{}}`
	})
	if !hasEmptyPutOptions {
		t.Fatalf("expected UpdateCategory(empty) to send {\"options\":{}}, got %+v", reqs)
	}
	hasPatchNullClear := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Method == http.MethodPatch && r.Path == "/kakera/api/v1/categories/movies/4k" && r.Body == `{"options":{"dir":null}}`
	})
	if !hasPatchNullClear {
		t.Fatalf("expected PatchCategory clear to send {\"options\":{\"dir\":null}}, got %+v", reqs)
	}
	hasClearTags := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Method == http.MethodPut && r.Path == "/kakera/api/v1/tasks/0123456789abcdef/tags" && r.Body == `{"tags":[]}`
	})
	if !hasClearTags {
		t.Fatalf("expected SetTaskTags(nil) to send {\"tags\":[]}, got %+v", reqs)
	}
	hasClearCat := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Method == http.MethodPut && r.Path == "/kakera/api/v1/tasks/0123456789abcdef/category" && r.Body == `{"category":null}`
	})
	if !hasClearCat {
		t.Fatalf("expected SetTaskCategory(None) to send {\"category\":null}, got %+v", reqs)
	}
	hasCatTagQuery := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Path == "/kakera/api/v1/tasks" && strings.Contains(r.Query, "category=movies%2F4k") &&
			strings.Contains(r.Query, "tag=4k") && strings.Contains(r.Query, "tag=hdr")
	})
	if !hasCatTagQuery {
		t.Fatalf("expected ListTasks category+tag query in %+v", reqs)
	}
	hasUncatUntagged := slices.ContainsFunc(reqs, func(r recordedTaxonomyReq) bool {
		return r.Path == "/kakera/api/v1/tasks" && strings.Contains(r.Query, "uncategorized=true") && strings.Contains(r.Query, "untagged=true")
	})
	if !hasUncatUntagged {
		t.Fatalf("expected ListTasks uncategorized+untagged query in %+v", reqs)
	}
}

func TestAPIClient_TaxonomyFailClosedValidation(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var zero cli.APIClient
	if _, err := zero.ListCategories(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ListCategories = %v", err)
	}
	if _, err := zero.GetCategory(ctx, "movies"); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetCategory = %v", err)
	}
	if _, err := zero.CreateCategory(ctx, cli.UpsertCategoryRequest{Name: "movies"}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.CreateCategory = %v", err)
	}
	if _, err := zero.ListTags(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ListTags = %v", err)
	}
	if _, err := zero.CreateTags(ctx, []string{"4k"}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.CreateTags = %v", err)
	}
	if _, err := zero.DeleteTag(ctx, "4k"); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.DeleteTag = %v", err)
	}
	if _, err := zero.SetTaskCategory(ctx, "0123456789abcdef", algebraic.Some("movies")); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.SetTaskCategory = %v", err)
	}
	if _, err := zero.SetTaskTags(ctx, "0123456789abcdef", nil); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.SetTaskTags = %v", err)
	}

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	const taskID = "0123456789abcdef"
	assertClientTaxonomyArgErrors(t, ctx, client, taskID)
}

func assertClientTaxonomyArgErrors(t *testing.T, ctx context.Context, client *cli.APIClient, taskID string) {
	t.Helper()
	if _, err := client.GetCategory(ctx, "../bad"); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("GetCategory(../bad) = %v", err)
	}
	if _, err := client.PatchCategory(ctx, "movies", cli.PatchCategoryRequest{}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("PatchCategory(empty) = %v, want ErrInvalidArgs", err)
	}
	if _, err := client.CreateTags(ctx, nil); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("CreateTags(nil) = %v", err)
	}
	if _, err := client.DeleteTag(ctx, "bad,tag"); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("DeleteTag(bad,tag) = %v", err)
	}
	if _, err := client.SetTaskCategory(ctx, "bad-id", algebraic.Some("movies")); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("SetTaskCategory(bad-id) = %v", err)
	}
	if _, err := client.SetTaskCategory(ctx, taskID, algebraic.Some("../bad")); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("SetTaskCategory(../bad) = %v", err)
	}
	if _, err := client.SetTaskCategory(ctx, taskID, algebraic.Some("")); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("SetTaskCategory(Some(\"\")) = %v, want ErrInvalidArgs", err)
	}
	if _, err := client.AddTaskTags(ctx, taskID, nil); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("AddTaskTags(nil) = %v", err)
	}
	if _, err := client.RemoveTaskTags(ctx, taskID, nil); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("RemoveTaskTags(nil) = %v", err)
	}
	if _, err := client.ListTasks(ctx, cli.ListTasksFilter{Category: "movies", Uncategorized: true}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ListTasks(cat+uncat) = %v", err)
	}
	if _, err := client.ListTasks(ctx, cli.ListTasksFilter{Tags: []string{"4k"}, Untagged: true}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ListTasks(tags+untagged) = %v", err)
	}
}

func TestCLI_AddAddTorrentLSAndStatusTaxonomy(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertParseTaxonomyFlags(t)
	assertRunAddAndLSAndRenderTaxonomy(t)
}

func assertParseTaxonomyFlags(t *testing.T) {
	t.Helper()
	addCmd, err := cli.ParseArgs([]string{"add", "--category", "movies/4k", "--tag", "pt,4k", "--tag", "hdr", "https://cdn.example/a.mkv"})
	if err != nil || addCmd.Kind != cli.CommandAdd || addCmd.Add.Category.OrElse("") != "movies/4k" ||
		!slices.Equal(addCmd.Add.Tags, []string{"4k", "hdr", "pt"}) {
		t.Fatalf("ParseArgs(add) = (%+v, %v)", addCmd, err)
	}

	torCmd, err := cli.ParseArgs([]string{"add-torrent", "--category", "anime", "--tag", "4k,bd", "sample.torrent"})
	if err != nil || torCmd.Kind != cli.CommandAddTorrent || torCmd.AddTorrent.Category.OrElse("") != "anime" ||
		!slices.Equal(torCmd.AddTorrent.Tags, []string{"4k", "bd"}) {
		t.Fatalf("ParseArgs(add-torrent) = (%+v, %v)", torCmd, err)
	}

	lsCmd, err := cli.ParseArgs([]string{"ls", "--category", "movies/4k", "--tag", "4k,hdr"})
	if err != nil || lsCmd.Kind != cli.CommandLS || lsCmd.LS.Category.OrElse("") != "movies/4k" ||
		!slices.Equal(lsCmd.LS.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("ParseArgs(ls) = (%+v, %v)", lsCmd, err)
	}
	lsEmpty, err := cli.ParseArgs([]string{"ls", "--uncategorized", "--untagged"})
	if err != nil || !lsEmpty.LS.Uncategorized || !lsEmpty.LS.Untagged {
		t.Fatalf("ParseArgs(ls uncat+untagged) = (%+v, %v)", lsEmpty, err)
	}

	for _, args := range [][]string{
		{"ls", "--category", "movies", "--uncategorized"},
		{"ls", "--tag", "4k", "--untagged"},
		{"ls", "--category", "../bad"},
		{"add", "--tag", "4k,", "https://cdn.example/a"},
		{"add-torrent", "--category", "../bad", "a.torrent"},
	} {
		if _, err := cli.ParseArgs(args); err == nil {
			t.Fatalf("ParseArgs(%v) expected error, got nil", args)
		}
	}

	for _, pair := range []struct {
		text string
		want string
	}{
		{cli.FormatAddUsage("kakera"), "--category"},
		{cli.FormatAddUsage("kakera"), "--tag"},
		{cli.FormatAddTorrentUsage("kakera"), "--category"},
		{cli.FormatLSUsage("kakera"), "--uncategorized"},
		{cli.FormatLSUsage("kakera"), "--untagged"},
	} {
		if !strings.Contains(pair.text, pair.want) {
			t.Fatalf("usage missing %q:\n%s", pair.want, pair.text)
		}
	}
}

func assertRunAddAndLSAndRenderTaxonomy(t *testing.T) {
	t.Helper()
	var (
		mu      sync.Mutex
		addBody cli.AddTaskRequest
		lsQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks":
			raw, _ := io.ReadAll(r.Body)
			var req cli.AddTaskRequest
			_ = jsonv2.Unmarshal(raw, &req)
			mu.Lock()
			addBody = req
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"pending","name":"film.mkv","category":"movies/4k","tags":["4k","hdr"],"uris":["https://cdn.example/film.mkv"],"progress":{"total_length":0,"completed_length":0,"uploaded_length":0},"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks":
			mu.Lock()
			lsQuery = r.URL.RawQuery
			mu.Unlock()
			_, _ = w.Write([]byte(`{"total":1,"items":[{"id":"0123456789abcdef","protocol":"http","state":"active","name":"film.mkv","category":"movies/4k","tags":["4k","hdr"],"uris":["https://cdn.example/film.mkv"],"progress":{"total_length":1024,"completed_length":512,"uploaded_length":0},"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}]}`))
		}
	}))
	defer srv.Close()

	addCmd, err := cli.ParseArgs([]string{"add", "--api-url", srv.URL, "--category", "movies/4k", "--tag", "hdr,4k", "https://cdn.example/film.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	var addOut bytes.Buffer
	if err := cli.RunClientCommandWithOptions(context.Background(), addCmd, cli.ClientExecOptions{Stdout: &addOut, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("run add: %v", err)
	}
	mu.Lock()
	if addBody.Category != "movies/4k" || !slices.Equal(addBody.Tags, []string{"4k", "hdr"}) {
		mu.Unlock()
		t.Fatalf("add request body = %+v", addBody)
	}
	mu.Unlock()

	lsCmd, err := cli.ParseArgs([]string{"ls", "--api-url", srv.URL, "--color", "never", "--category", "movies/4k", "--tag", "4k,hdr"})
	if err != nil {
		t.Fatal(err)
	}
	var lsOut bytes.Buffer
	if err := cli.RunClientCommandWithOptions(context.Background(), lsCmd, cli.ClientExecOptions{Stdout: &lsOut, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("run ls: %v", err)
	}
	mu.Lock()
	if !strings.Contains(lsQuery, "category=movies%2F4k") || !strings.Contains(lsQuery, "tag=4k") || !strings.Contains(lsQuery, "tag=hdr") {
		mu.Unlock()
		t.Fatalf("ls query = %q", lsQuery)
	}
	mu.Unlock()
	if !strings.Contains(lsOut.String(), "CATEGORY") || !strings.Contains(lsOut.String(), "movies/4k") || !strings.Contains(lsOut.String(), "[4k, hdr]") {
		t.Fatalf("ls table missing category/tags:\n%s", lsOut.String())
	}

	var detOut bytes.Buffer
	styler := termstyle.NewStyler(false)
	dto := cli.TaskDTO{
		ID:       "0123456789abcdef",
		Protocol: "http",
		State:    "completed",
		Name:     "film.mkv",
		Category: "movies/4k",
		Tags:     []string{"4k", "hdr"},
	}
	if err := cli.RenderTaskDetail(&detOut, dto, styler); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detOut.String(), "Category:") || !strings.Contains(detOut.String(), "movies/4k") ||
		!strings.Contains(detOut.String(), "Tags:") || !strings.Contains(detOut.String(), "4k, hdr") {
		t.Fatalf("RenderTaskDetail missing category/tags:\n%s", detOut.String())
	}
}
