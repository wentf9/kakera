package hook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

const (
	webhookContentType     = "application/json"
	webhookUserAgent       = "Kakera-hook"
	webhookSignatureHeader = "X-Kakera-Signature-256"
	webhookHookHeader      = "X-Kakera-Hook"
	maxWebhookDrainBytes   = 4096
)

type webhookFilePayload struct {
	Index           int    `json:"index"`
	Path            string `json:"path"`
	RelPath         string `json:"rel_path"`
	Length          int64  `json:"length"`
	CompletedLength int64  `json:"completed_length"`
	Selected        bool   `json:"selected"`
}

type webhookPayload struct {
	Hook         string               `json:"hook"`
	GID          string               `json:"gid"`
	TaskID       int64                `json:"task_id"`
	Name         string               `json:"name"`
	Category     string               `json:"category,omitempty"`
	Tags         []string             `json:"tags"`
	TargetDir    string               `json:"target_dir"`
	Files        []webhookFilePayload `json:"files"`
	ErrorCode    int                  `json:"error_code"`
	ErrorMessage string               `json:"error_message"`
	OccurredAt   time.Time            `json:"occurred_at"`
}

func encodeWebhookPayload(ev ports.HookEvent) ([]byte, error) {
	safe := ev.Redacted()
	files := make([]webhookFilePayload, len(safe.Files))
	for i, f := range safe.Files {
		files[i] = webhookFilePayload{
			Index:           f.Index,
			Path:            redact.Text(joinEventFilePath(safe.TargetDir, f.RelPath)),
			RelPath:         redact.Text(f.RelPath.SlashPath()),
			Length:          f.Length,
			CompletedLength: f.CompletedLength,
			Selected:        f.Selected,
		}
	}
	category := ""
	if cat, ok := safe.Category.Get(); ok {
		category = redact.Text(cat.String())
	}
	tags := make([]string, len(safe.Tags))
	for i, tg := range safe.Tags {
		tags[i] = redact.Text(tg.String())
	}
	payload := webhookPayload{
		Hook:         safe.Hook.String(),
		GID:          safe.GID.String(),
		TaskID:       int64(safe.TaskID),
		Name:         redact.Text(safe.Name),
		Category:     category,
		Tags:         tags,
		TargetDir:    redact.Text(safe.TargetDir.Raw()),
		Files:        files,
		ErrorCode:    safe.ErrorCode,
		ErrorMessage: safe.ErrorMessage,
		OccurredAt:   safe.OccurredAt.UTC(),
	}
	return jsonv2.Marshal(payload)
}

func (d *Dispatcher) deliverWebhook(ctx context.Context, target *compiledWebhook, ev ports.HookEvent, body []byte) {
	var signature string
	if target.secret.IsValid() {
		signature = signWebhookPayload(target.secret, body)
	}

	totalAttempts := 1 + target.maxRetries
	attemptsMade := 0
	var lastStatus int
	var lastErr error
	for attempt := range totalAttempts {
		if ctx.Err() != nil {
			return
		}
		attemptsMade++
		status, retryable, err := d.sendWebhookOnce(ctx, target, ev.Hook.String(), body, signature)
		if err == nil {
			return
		}
		lastStatus = status
		lastErr = err
		if !retryable || attempt+1 >= totalAttempts || ctx.Err() != nil {
			break
		}
		delay := computeWebhookBackoff(target.retryBaseWait, attempt)
		if sleepErr := d.clock.Sleep(ctx, delay); sleepErr != nil {
			return
		}
	}

	attrs := []any{
		slog.String("hook", ev.Hook.String()),
		slog.String("gid", ev.GID.String()),
		slog.String("url", target.redactedURL),
		slog.Int("attempts", attemptsMade),
	}
	if lastStatus > 0 {
		attrs = append(attrs, slog.Int("status", lastStatus))
	}
	if lastErr != nil {
		attrs = append(attrs, slog.String("err", redact.Text(lastErr.Error())))
	}
	d.logger.Warn("hook: webhook delivery failed", attrs...)
}

func (d *Dispatcher) sendWebhookOnce(
	ctx context.Context,
	target *compiledWebhook,
	hookName string,
	body []byte,
	signature string,
) (status int, retryable bool, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, target.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target.url, bytes.NewReader(body))
	if err != nil {
		return 0, false, fmt.Errorf("%w: build request: %s", ErrWebhookDeliveryFailed, redact.Text(err.Error()))
	}
	for k, v := range target.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", webhookContentType)
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set(webhookHookHeader, hookName)
	if signature != "" {
		req.Header.Set(webhookSignatureHeader, signature)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		return 0, true, fmt.Errorf("%w: %s", ErrWebhookDeliveryFailed, redact.Text(err.Error()))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookDrainBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, false, nil
	}
	isRetryable := resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusRequestTimeout ||
		(resp.StatusCode >= 500 && resp.StatusCode < 600)
	return resp.StatusCode, isRetryable, fmt.Errorf("%w: HTTP %d", ErrWebhookDeliveryFailed, resp.StatusCode)
}

func signWebhookPayload(box secret.Box, body []byte) string {
	key, ok := box.Reveal()
	if !ok {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func computeWebhookBackoff(base time.Duration, attempt int) time.Duration {
	delay := base
	for range attempt {
		if delay >= maxWebhookRetryWait/2 {
			return maxWebhookRetryWait
		}
		delay *= 2
	}
	if delay > maxWebhookRetryWait {
		return maxWebhookRetryWait
	}
	return delay
}
