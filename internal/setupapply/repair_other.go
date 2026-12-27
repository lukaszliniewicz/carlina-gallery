//go:build !linux

package setupapply

import "context"

func repairInstalled(context.Context) (RepairResult, error) {
	return RepairResult{Runtime: RepairStageNotApplicable, Link: RepairStageNotApplicable,
		Lifecycle: RepairStageNotApplicable, Readiness: RepairStageNotApplicable}, ErrUnsupported
}
