package server

import (
	"context"

	"connectrpc.com/connect/v2"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
)

// idempotencyKeyHeader is the conventional HTTP header for an idempotency key. AddLineItem accepts the key there as
// well as in the request body.
const idempotencyKeyHeader = "Idempotency-Key"

// idempotencyKeyConflict is the error message when the header and the body carry different idempotency keys.
const idempotencyKeyConflict = "the Idempotency-Key header and the request's idempotency_key differ"

// idempotencyKeyStream fills in the idempotency key of the AddLineItemRequests it receives.
type idempotencyKeyStream struct {
	connect.ServerStream

	key string
}

// idempotencyKeyInterceptor copies an Idempotency-Key header into an AddLineItemRequest that has no idempotency_key,
// on every protocol. It must run before validation, which requires the key.
func idempotencyKeyInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			info, ok := connect.CallInfoForServerContext(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}

			key := info.RequestHeader().Get(idempotencyKeyHeader)
			if key == "" {
				return next(ctx, spec, stream)
			}

			return next(ctx, spec, &idempotencyKeyStream{ServerStream: stream, key: key})
		}
	}
}

// Receive reads the next request and gives an AddLineItemRequest without a key the header's. A request whose own key
// differs from the header's is ambiguous, so it is rejected rather than either key being picked.
func (s *idempotencyKeyStream) Receive(msg any) error {
	if err := s.ServerStream.Receive(msg); err != nil {
		return err //nolint:wrapcheck // Receive's errors, such as io.EOF, must reach the caller unchanged.
	}

	request, ok := msg.(*feesv1.AddLineItemRequest)
	if !ok {
		return nil
	}

	switch request.GetIdempotencyKey() {
	case "":
		request.IdempotencyKey = s.key
	case s.key:
	default:
		return connect.NewError(connect.CodeInvalidArgument, idempotencyKeyConflict)
	}

	return nil
}
