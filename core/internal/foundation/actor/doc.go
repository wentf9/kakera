package actor

import "errors"

var ErrActorNotInitialized = errors.New("actor: DualActor is not initialized")

var ErrActorAlreadyStarted = errors.New("actor: DualActor is already running")

var ErrActorStopped = errors.New("actor: DualActor has stopped")

var ErrInvalidActorConfig = errors.New("actor: invalid DualActor configuration")

var ErrNilContext = errors.New("actor: context must not be nil")
