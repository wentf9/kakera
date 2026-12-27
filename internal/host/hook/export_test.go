package hook

import "context"

func (d *Dispatcher) WebhookSecretsClearedForTest() bool {
	if d == nil {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.snap == nil {
		return true
	}
	for _, target := range d.snap.webhooks {
		if target.secret.IsValid() {
			return false
		}
	}
	return true
}

func (d *Dispatcher) WaitFlushWaitersForTest(ctx context.Context, want int) bool {
	if d == nil {
		return false
	}
	for {
		d.mu.Lock()
		if len(d.waiters) >= want {
			d.mu.Unlock()
			return true
		}
		if d.closed {
			d.mu.Unlock()
			return false
		}
		ch := d.waitersChanged
		d.mu.Unlock()
		if ch == nil {
			return false
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}
