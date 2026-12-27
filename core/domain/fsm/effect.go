package fsm

//kakera:failclosed
type HookKind uint8

const (
	HookInvalid HookKind = iota
	HookStart
	HookPause
	HookStop
	HookComplete
	HookError
	HookBtComplete
)

func (h HookKind) IsValid() bool {
	return h >= HookStart && h <= HookBtComplete
}

func (h HookKind) String() string {
	switch h {
	case HookStart:
		return "on-download-start"
	case HookPause:
		return "on-download-pause"
	case HookStop:
		return "on-download-stop"
	case HookComplete:
		return "on-download-complete"
	case HookError:
		return "on-download-error"
	case HookBtComplete:
		return "on-bt-download-complete"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type TaskEffect interface {
	sealedTaskEffect()
	Name() string
}

type EffectPersistState struct {
	State TaskState
}

type EffectStartSession struct{}

type EffectPauseSession struct {
	Force bool
}

type EffectCancelSession struct {
	Force bool
}

type EffectVerifyChecksum struct{}

type EffectFinalizeFiles struct{}

type EffectDispatchHook struct {
	Hook HookKind
}

type EffectScheduleNext struct{}

type EffectResetProgress struct{}

func (*EffectPersistState) sealedTaskEffect()   {}
func (*EffectStartSession) sealedTaskEffect()   {}
func (*EffectPauseSession) sealedTaskEffect()   {}
func (*EffectCancelSession) sealedTaskEffect()  {}
func (*EffectVerifyChecksum) sealedTaskEffect() {}
func (*EffectFinalizeFiles) sealedTaskEffect()  {}
func (*EffectDispatchHook) sealedTaskEffect()   {}
func (*EffectScheduleNext) sealedTaskEffect()   {}
func (*EffectResetProgress) sealedTaskEffect()  {}

func (*EffectPersistState) Name() string { return "persist-state" }

func (*EffectStartSession) Name() string { return "start-session" }

func (*EffectPauseSession) Name() string { return "pause-session" }

func (*EffectCancelSession) Name() string { return "cancel-session" }

func (*EffectVerifyChecksum) Name() string { return "verify-checksum" }

func (*EffectFinalizeFiles) Name() string { return "finalize-files" }

func (*EffectDispatchHook) Name() string { return "dispatch-hook" }

func (*EffectScheduleNext) Name() string { return "schedule-next" }

func (*EffectResetProgress) Name() string { return "reset-progress" }
