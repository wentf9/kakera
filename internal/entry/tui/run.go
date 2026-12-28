package tui

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/entry/cli"
)

func Run(ctx context.Context, cfg Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	progCtx, cancelProg := context.WithCancel(ctx)
	defer cancelProg()

	model, err := newModelWithContext(cfg, func() context.Context { return progCtx })
	if err != nil {
		return err
	}
	defer model.Close()

	opts := buildProgramOptions(progCtx, cfg)
	prog := tea.NewProgram(model, opts...)

	nursery, err := conc.NewNursery(progCtx)
	if err != nil {
		return fmt.Errorf("tui: create watcher nursery: %w", err)
	}

	var interrupted atomic.Bool
	if err := startWatchers(nursery, prog, model.client, cfg.InterruptCh, &interrupted, cancelProg); err != nil {
		_ = nursery.Close()
		return err
	}

	_, runErr := prog.Run()
	cancelProg()
	_ = nursery.Close()

	if runErr == nil {
		return nil
	}
	if interrupted.Load() && isExpectedInterruptErr(runErr) {
		return nil
	}
	if ctx.Err() != nil && isExpectedInterruptErr(runErr) {
		return nil
	}
	return fmt.Errorf("tui: %s", redactTUIError(runErr, cfg.Token))
}

func buildProgramOptions(progCtx context.Context, cfg Config) []tea.ProgramOption {
	opts := []tea.ProgramOption{
		tea.WithContext(progCtx),
	}
	if cfg.InterruptCh != nil {
		opts = append(opts, tea.WithoutSignalHandler())
	}
	if cfg.Input != nil {
		opts = append(opts, tea.WithInput(cfg.Input))
	}
	if cfg.Output != nil {
		opts = append(opts, tea.WithOutput(cfg.Output))
	}
	return opts
}

func startWatchers(
	nursery *conc.Nursery,
	prog *tea.Program,
	client *cli.APIClient,
	interruptCh <-chan struct{},
	interrupted *atomic.Bool,
	cancelProg context.CancelFunc,
) error {
	if interruptCh != nil {
		if err := nursery.Go(func(watchCtx context.Context) error {
			select {
			case <-watchCtx.Done():
				return nil
			case <-interruptCh:
				interrupted.Store(true)
				prog.Quit()
				cancelProg()
				return nil
			}
		}); err != nil {
			return fmt.Errorf("tui: start interrupt watcher: %w", err)
		}
	}
	if client != nil && client.IsValid() {
		if err := nursery.Go(func(watchCtx context.Context) error {
			// Intentionally ignore StreamEvents errors: SSE is best-effort and tea.Tick polling provides fallback if /kakera/api/v1/events is absent or closes.
			_ = client.StreamEvents(watchCtx, func(ev cli.SSEEvent) error {
				if watchCtx.Err() != nil {
					return watchCtx.Err()
				}
				prog.Send(sseRefreshMsg{event: ev.Event})
				return nil
			})
			return nil
		}); err != nil {
			return fmt.Errorf("tui: start SSE watcher: %w", err)
		}
	}
	return nil
}

func isExpectedInterruptErr(err error) bool {
	return errors.Is(err, tea.ErrInterrupted) ||
		errors.Is(err, tea.ErrProgramKilled) ||
		errors.Is(err, context.Canceled)
}
