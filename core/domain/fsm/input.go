package fsm

import "github.com/wentf9/kakera/core/domain/task"

//kakera:failclosed
type TaskInput interface {
	sealedTaskInput()
	Name() string
	present() bool
}

type InputSchedule struct {
	ResumeSeeding bool
}

type InputMetadataResolved struct{}

type InputDownloadFinished struct {
	VerifyChecksum bool
}

type VerifySuccessOutcome uint8

const (
	VerifySuccessFinalize VerifySuccessOutcome = iota
	VerifySuccessCompleted
	VerifySuccessPaused
)

type InputVerifySucceeded struct {
	Outcome VerifySuccessOutcome
}

type InputRecheck struct{}

type InputVerifyFailed struct {
	Kind    task.ErrorKind
	Message string
}

type InputFinalizeSucceeded struct {
	Seed bool
}

type InputSeedingFinished struct{}

type InputPause struct {
	Force bool
}

type InputUnpause struct{}

type InputRequeue struct{}

type InputRemove struct {
	Force bool
}

type InputFatalError struct {
	Kind    task.ErrorKind
	Message string
}

type InputRecover struct {
	Resume          bool
	PartMissing     bool
	RestoreComplete bool
}

func (*InputSchedule) sealedTaskInput()          {}
func (*InputMetadataResolved) sealedTaskInput()  {}
func (*InputDownloadFinished) sealedTaskInput()  {}
func (*InputVerifySucceeded) sealedTaskInput()   {}
func (*InputRecheck) sealedTaskInput()           {}
func (*InputVerifyFailed) sealedTaskInput()      {}
func (*InputFinalizeSucceeded) sealedTaskInput() {}
func (*InputSeedingFinished) sealedTaskInput()   {}
func (*InputPause) sealedTaskInput()             {}
func (*InputUnpause) sealedTaskInput()           {}
func (*InputRequeue) sealedTaskInput()           {}
func (*InputRemove) sealedTaskInput()            {}
func (*InputFatalError) sealedTaskInput()        {}
func (*InputRecover) sealedTaskInput()           {}

func (*InputSchedule) Name() string { return "schedule" }

func (*InputMetadataResolved) Name() string { return "metadata-resolved" }

func (*InputDownloadFinished) Name() string { return "download-finished" }

func (*InputVerifySucceeded) Name() string { return "verify-succeeded" }

func (*InputRecheck) Name() string { return "recheck" }

func (*InputVerifyFailed) Name() string { return "verify-failed" }

func (*InputFinalizeSucceeded) Name() string { return "finalize-succeeded" }

func (*InputSeedingFinished) Name() string { return "seeding-finished" }

func (*InputPause) Name() string { return "pause" }

func (*InputUnpause) Name() string { return "unpause" }

func (*InputRequeue) Name() string { return "requeue" }

func (*InputRemove) Name() string { return "remove" }

func (*InputFatalError) Name() string { return "fatal-error" }

func (*InputRecover) Name() string { return "recover" }

func (in *InputSchedule) present() bool          { return in != nil }
func (in *InputMetadataResolved) present() bool  { return in != nil }
func (in *InputDownloadFinished) present() bool  { return in != nil }
func (in *InputVerifySucceeded) present() bool   { return in != nil }
func (in *InputRecheck) present() bool           { return in != nil }
func (in *InputVerifyFailed) present() bool      { return in != nil }
func (in *InputFinalizeSucceeded) present() bool { return in != nil }
func (in *InputSeedingFinished) present() bool   { return in != nil }
func (in *InputPause) present() bool             { return in != nil }
func (in *InputUnpause) present() bool           { return in != nil }
func (in *InputRequeue) present() bool           { return in != nil }
func (in *InputRemove) present() bool            { return in != nil }
func (in *InputFatalError) present() bool        { return in != nil }
func (in *InputRecover) present() bool           { return in != nil }
