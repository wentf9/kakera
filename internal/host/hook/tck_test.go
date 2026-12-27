package hook_test

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

type tckWebhookFilePayload struct {
	Index           int    `json:"index"`
	Path            string `json:"path"`
	RelPath         string `json:"rel_path"`
	Length          int64  `json:"length"`
	CompletedLength int64  `json:"completed_length"`
	Selected        bool   `json:"selected"`
}

type tckWebhookPayload struct {
	Hook         string                  `json:"hook"`
	TaskID       string                  `json:"task_id"`
	Name         string                  `json:"name"`
	Category     string                  `json:"category,omitempty"`
	Tags         []string                `json:"tags"`
	TargetDir    string                  `json:"target_dir"`
	Files        []tckWebhookFilePayload `json:"files"`
	ErrorKind    string                  `json:"error_kind"`
	ErrorMessage string                  `json:"error_message"`
	OccurredAt   time.Time               `json:"occurred_at"`
}

func TestHookDispatcher_TCK(t *testing.T) {
	defer goleak.VerifyNone(t)

	tck.RunHookDispatcherSuite(t, tck.HookDispatcherFactory{
		NewCase: newHostHookDispatcherTCKCase,
	})
}

func newTCKHTTPClient(srv *httptest.Server) *http.Client {
	client := srv.Client()
	if tr, ok := client.Transport.(*http.Transport); ok {
		trCopy := tr.Clone()
		trCopy.DisableKeepAlives = true
		client.Transport = trCopy
	}
	return client
}

func newHostHookDispatcherTCKCase(t *testing.T) tck.HookDispatcherCase {
	t.Helper()

	var (
		mu        sync.Mutex
		delivered []ports.HookEvent
		reqErrs   []error
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			mu.Lock()
			reqErrs = append(reqErrs, fmt.Errorf("read webhook body: %w", readErr))
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var payload tckWebhookPayload
		if err := jsonv2.Unmarshal(body, &payload, jsonv2.RejectUnknownMembers(true)); err != nil {
			mu.Lock()
			reqErrs = append(reqErrs, fmt.Errorf("decode webhook payload: %w", err))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		taskID, idErr := task.ParseTaskID(payload.TaskID)
		if idErr != nil {
			mu.Lock()
			reqErrs = append(reqErrs, fmt.Errorf("parse webhook task_id %q: %w", payload.TaskID, idErr))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		errKind, errKindErr := task.ParseErrorKind(payload.ErrorKind)
		if errKindErr != nil {
			mu.Lock()
			reqErrs = append(reqErrs, fmt.Errorf("parse webhook error_kind %q: %w", payload.ErrorKind, errKindErr))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		hookKind, ok := parseTCKHookKind(payload.Hook)
		if !ok || r.Header.Get("X-Kakera-Hook") != payload.Hook {
			mu.Lock()
			reqErrs = append(reqErrs, fmt.Errorf("unexpected hook kind body=%q header=%q", payload.Hook, r.Header.Get("X-Kakera-Hook")))
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ev := ports.HookEvent{
			Hook:         hookKind,
			TaskID:       taskID,
			Name:         payload.Name,
			ErrorKind:    errKind,
			ErrorMessage: payload.ErrorMessage,
			OccurredAt:   payload.OccurredAt,
		}
		mu.Lock()
		delivered = append(delivered, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.SetKeepAlivesEnabled(false)
	client := newTCKHTTPClient(srv)

	disp, err := hook.NewDispatcher(hook.Config{
		Clock:      sys.NewRealClock(),
		HTTPClient: client,
		Workers:    2,
		Webhooks: []hook.WebhookTarget{
			{
				URL:         srv.URL,
				Timeout:     5 * time.Second,
				RetryPolicy: hook.NoRetries(),
			},
		},
	})
	if err != nil {
		srv.Close()
		t.Fatalf("NewDispatcher: %v", err)
	}

	t.Cleanup(func() {
		_ = disp.Close()
		client.CloseIdleConnections()
		srv.Close()
		mu.Lock()
		errs := slices.Clone(reqErrs)
		mu.Unlock()
		for _, rErr := range errs {
			t.Errorf("tck webhook handler error: %v", rErr)
		}
	})

	return tck.HookDispatcherCase{
		Dispatcher: disp,
		DeliveredEvents: func() []ports.HookEvent {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(delivered)
		},
		SlowDispatcher: newSlowHostHookDispatcher,
	}
}

func newSlowHostHookDispatcher(t *testing.T) ports.HookDispatcher {
	t.Helper()

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.SetKeepAlivesEnabled(false)
	client := newTCKHTTPClient(srv)

	disp, err := hook.NewDispatcher(hook.Config{
		Clock:      sys.NewRealClock(),
		HTTPClient: client,
		Workers:    1,
		Webhooks: []hook.WebhookTarget{
			{
				URL:         srv.URL,
				Timeout:     5 * time.Second,
				RetryPolicy: hook.NoRetries(),
			},
		},
	})
	if err != nil {
		close(release)
		srv.Close()
		t.Fatalf("NewDispatcher(slow): %v", err)
	}

	t.Cleanup(func() {
		close(release)
		_ = disp.Close()
		client.CloseIdleConnections()
		srv.Close()
	})
	return disp
}

func parseTCKHookKind(raw string) (fsm.HookKind, bool) {
	switch raw {
	case fsm.HookStart.String():
		return fsm.HookStart, true
	case fsm.HookPause.String():
		return fsm.HookPause, true
	case fsm.HookStop.String():
		return fsm.HookStop, true
	case fsm.HookComplete.String():
		return fsm.HookComplete, true
	case fsm.HookError.String():
		return fsm.HookError, true
	case fsm.HookBtComplete.String():
		return fsm.HookBtComplete, true
	default:
		return fsm.HookInvalid, false
	}
}
