// This file lets the API call a runner that is in the same process, without a
// gRPC connection.

package runnerctl

import (
	"sync/atomic"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/grpc/pb"
)

// localControl is the runner of this process. When it is set, every control
// call goes to it and the target, API key and TLS arguments are not used.
var localControl atomic.Pointer[pb.SandboxControlServer]

// UseLocal makes control serve every control call. The errors it returns reach
// the caller as they are, so they must be gRPC status errors.
func UseLocal(control pb.SandboxControlServer) {
	if control == nil {
		localControl.Store(nil)
		return
	}
	localControl.Store(&control)
}

func local() pb.SandboxControlServer {
	if control := localControl.Load(); control != nil {
		return *control
	}
	return nil
}
