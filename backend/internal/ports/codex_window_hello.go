package ports

import "context"

// CodexWindowHelloFactory prepares only the account-bound, fixed hello operation.
// The implementation pins a managed binary and isolates both RPC and exec.
type CodexWindowHelloFactory interface {
	PrepareWindowHello(context.Context, CodexAccountContext, string) (CodexWindowHelloNative, string)
}

// CodexWindowHelloNative owns one request's native resources. Prepare and
// ReadCapacity never send a model turn. Hello must check admission immediately
// before Start and call started only after Start succeeds.
type CodexWindowHelloNative interface {
	ReadCapacity(context.Context) (CodexCapacityObservation, error)
	Hello(ctx context.Context, admit func() error, started func()) (reason string, err error)
	Close() error
}
