//go:build !browse

package executors

import (
	"context"

	"github.com/V-T-V/reins/proto"
)

// stubBrowseExecutor is used when the optional browser build tag is disabled.
type stubBrowseExecutor struct{}

func newBrowseImpl() BrowseExecutor { return &stubBrowseExecutor{} }

func (e *stubBrowseExecutor) Type() string { return proto.TaskBrowse }

func (e *stubBrowseExecutor) Exec(_ context.Context, _ []byte, _ ProgressFunc) proto.TaskResult {
	return fail("", "browse 执行器未编译（需用 -tags browse 编译，并安装 Chrome）")
}
