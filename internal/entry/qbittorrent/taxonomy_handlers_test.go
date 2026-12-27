package qbittorrent

import (
	jsonv2 "encoding/json/v2"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
)

func TestTaxonomyCategories_LifecycleAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	ih := mustQBIH(t, "7777777777777777777777777777777777777777")
	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{ID: 50, Protocol: task.ProtocolBitTorrent, State: task.StateActive, InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/dl")},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Empty category -> 400; invalid name -> 409.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/createCategory", url.Values{"category": {""}}); r.Code != http.StatusBadRequest {
		t.Fatalf("createCategory empty = %d, want 400", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/createCategory", url.Values{"category": {"bad/\\name"}}); r.Code != http.StatusConflict {
		t.Fatalf("createCategory invalid = %d, want 409", r.Code)
	}

	// Create, duplicate -> 409, list.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/createCategory", url.Values{"category": {"tv-sonarr"}, "savePath": {"/dl/tv"}}); r.Code != http.StatusOK {
		t.Fatalf("createCategory valid = (%d, %q)", r.Code, r.Body.String())
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/createCategory", url.Values{"category": {"tv-sonarr"}}); r.Code != http.StatusConflict {
		t.Fatalf("createCategory dup = %d, want 409", r.Code)
	}

	// Edit savePath and clear savePath when empty.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/editCategory", url.Values{"category": {"tv-sonarr"}, "savePath": {"/dl/tv2"}}); r.Code != http.StatusOK {
		t.Fatalf("editCategory update = %d", r.Code)
	}
	listRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/categories", nil)
	var cats map[string]categoryDTO
	if listRec.Code != http.StatusOK || jsonv2.Unmarshal(listRec.Body.Bytes(), &cats) != nil || cats["tv-sonarr"].SavePath != "/dl/tv2" {
		t.Fatalf("categories after edit = (%d, %+v)", listRec.Code, cats)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/editCategory", url.Values{"category": {"tv-sonarr"}, "savePath": {""}}); r.Code != http.StatusOK {
		t.Fatalf("editCategory clear = %d", r.Code)
	}
	listRec = doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/categories", nil)
	_ = jsonv2.Unmarshal(listRec.Body.Bytes(), &cats)
	if cats["tv-sonarr"].SavePath != "" {
		t.Fatalf("editCategory clear failed: %+v", cats)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/editCategory", url.Values{"category": {"missing"}}); r.Code != http.StatusConflict {
		t.Fatalf("editCategory missing = %d, want 409", r.Code)
	}

	// setCategory missing -> 409; valid -> sets; empty -> clears.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setCategory", url.Values{"hashes": {ih.String()}, "category": {"nope"}}); r.Code != http.StatusConflict {
		t.Fatalf("setCategory missing = %d, want 409", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setCategory", url.Values{"hashes": {ih.String()}, "category": {"tv-sonarr"}}); r.Code != http.StatusOK {
		t.Fatalf("setCategory valid = %d", r.Code)
	}
	if gotCat, ok := fb.tasks[0].Category.Get(); !ok || gotCat.String() != "tv-sonarr" {
		t.Fatalf("task category = (%v, %v), want tv-sonarr", gotCat, ok)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setCategory", url.Values{"hashes": {ih.String()}, "category": {""}}); r.Code != http.StatusOK {
		t.Fatalf("setCategory clear = %d", r.Code)
	}
	if fb.tasks[0].Category.IsSome() {
		t.Fatalf("task category not cleared: %v", fb.tasks[0].Category)
	}

	// removeCategories (newline-separated, ignores missing).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/removeCategories", url.Values{"categories": {"tv-sonarr\nnonexistent\n"}}); r.Code != http.StatusOK {
		t.Fatalf("removeCategories = %d", r.Code)
	}
	if len(fb.categories) != 0 {
		t.Fatalf("categories not removed: %+v", fb.categories)
	}
}

func TestTaxonomyTags_Lifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	ih := mustQBIH(t, "8888888888888888888888888888888888888888")
	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{ID: 60, Protocol: task.ProtocolBitTorrent, State: task.StateActive, InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/dl")},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/createTags", url.Values{"tags": {"sonarr, 4k"}}); r.Code != http.StatusOK {
		t.Fatalf("createTags = %d", r.Code)
	}
	rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/tags", nil)
	var tags []string
	if rec.Code != http.StatusOK || jsonv2.Unmarshal(rec.Body.Bytes(), &tags) != nil || !slices.Equal(tags, []string{"sonarr", "4k"}) {
		t.Fatalf("tags list = (%d, %v)", rec.Code, tags)
	}

	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/addTags", url.Values{"hashes": {ih.String()}, "tags": {"sonarr, 4k"}}); r.Code != http.StatusOK {
		t.Fatalf("addTags = %d", r.Code)
	}
	if len(fb.tasks[0].Tags) != 2 {
		t.Fatalf("task tags after add = %v", fb.tasks[0].Tags)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/removeTags", url.Values{"hashes": {ih.String()}, "tags": {"4k"}}); r.Code != http.StatusOK {
		t.Fatalf("removeTags(4k) = %d", r.Code)
	}
	if len(fb.tasks[0].Tags) != 1 || fb.tasks[0].Tags[0].String() != "sonarr" {
		t.Fatalf("task tags after remove(4k) = %v", fb.tasks[0].Tags)
	}
	// Empty tags on removeTags clears all tags from matching torrents.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/removeTags", url.Values{"hashes": {ih.String()}, "tags": {""}}); r.Code != http.StatusOK {
		t.Fatalf("removeTags(all) = %d", r.Code)
	}
	if len(fb.tasks[0].Tags) != 0 {
		t.Fatalf("task tags after removeTags(all) = %v", fb.tasks[0].Tags)
	}

	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/deleteTags", url.Values{"tags": {"sonarr, nonexistent"}}); r.Code != http.StatusOK {
		t.Fatalf("deleteTags = %d", r.Code)
	}
	if len(fb.tags) != 1 || fb.tags[0].Name.String() != "4k" {
		t.Fatalf("remaining tags = %+v, want [4k]", fb.tags)
	}
}
