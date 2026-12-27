package fsm

import "errors"

//kakera:failclosed
type TaskState interface { // want TaskState:"failclosedsum"
	sealedTaskState()
}

type StatePending struct{}

func (*StatePending) sealedTaskState() {}

type StateActive struct{}

func (*StateActive) sealedTaskState() {}

type AuthVerdict interface {
	sealedVerdict()
}

type VerdictReject struct{}

func (*VerdictReject) sealedVerdict() {}

type VerdictApprove struct{}

func (*VerdictApprove) sealedVerdict() {}

func checkTaskStateValid(s TaskState) error {
	switch s.(type) {
	case *StatePending, *StateActive:
		return nil
	default:
		return errors.New("invalid task state")
	}
}

func checkTaskStateMissingDefault(s TaskState) error {
	switch s.(type) { // want "sumexhaust: 安全决策封闭类型 TaskState 的 type switch 必须包含 fail-closed default 分支"
	case *StatePending, *StateActive:
		return nil
	}
	return errors.New("unreachable")
}

func checkAuthVerdictValid(v AuthVerdict) error {
	switch v.(type) {
	case *VerdictReject:
		return errors.New("rejected")
	case *VerdictApprove:
		return nil
	default:
		return errors.New("fail closed")
	}
}

func checkAuthVerdictFailOpen(v AuthVerdict) (AuthVerdict, error) {
	switch v.(type) {
	case *VerdictReject:
		return &VerdictReject{}, nil
	case *VerdictApprove:
		return &VerdictApprove{}, nil
	default:
		return &VerdictApprove{}, nil // want "sumexhaust: 安全决策 default 分支禁止返回放行值（fail-open）"
	}
}
