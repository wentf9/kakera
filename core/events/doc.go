package events

import (
	"context"
	"errors"
	"iter"
)

const (
	DefaultMaxCoalesceKeys = 1024
	MaxErrorMessageBytes   = 4096
	MaxOptionKeys          = 256
	MaxOptionKeyBytes      = 64
)

var ErrNilContext = errors.New("events: context must not be nil")

var ErrInvalidEvent = errors.New("events: invalid event instance or variant fields")

var ErrInvalidEventMeta = errors.New("events: invalid EventMeta (seq must be positive and timestamp non-zero)")

var ErrInvalidTaskID = errors.New("events: task event requires a valid task ID")

var ErrInvalidStateKind = errors.New("events: invalid task state kind")

var ErrInvalidProtocol = errors.New("events: invalid task protocol")

var ErrInvalidProgress = errors.New("events: invalid progress snapshot")

var ErrInvalidGlobalStat = errors.New("events: invalid global stat snapshot")

var ErrInvalidErrorKind = errors.New("events: task error event requires a valid ErrorKind")

var ErrInvalidOptionKeys = errors.New("events: invalid changed option keys")

var ErrInvalidBusConfig = errors.New("events: invalid SystemBus configuration")

var ErrBusNotInitialized = errors.New("events: SystemBus is not initialized")

var ErrBusClosed = errors.New("events: SystemBus is closed")

var ErrBusSubscriberLimit = errors.New("events: SystemBus subscriber limit reached")

var ErrSubscriptionNotInitialized = errors.New("events: SystemSubscription is not initialized")

var ErrInvalidStreamConfig = errors.New("events: invalid OperationStream configuration")

var ErrStreamNotInitialized = errors.New("events: OperationStream is not initialized")

var ErrStreamClosed = errors.New("events: OperationStream is closed")

func iterNextStream(ctx context.Context, next func(context.Context) (Event, bool, error)) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		for {
			ev, ok, err := next(ctx)
			if err != nil {
				yield(nil, err)
				return
			}
			if !ok || !yield(ev, nil) {
				return
			}
		}
	}
}
