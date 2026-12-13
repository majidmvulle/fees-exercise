package server

import (
	"context"
	"io"

	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/vanguard"
	"google.golang.org/genproto/googleapis/rpc/status"
)

// restCodec encodes REST bodies as Vanguard's JSON codec does, except error bodies. Vanguard writes every field of a
// message, empty ones included, so a client always sees each field of a response. In an error body that only adds
// noise: each violation of a failed validation carried "keyType": null and the like. Errors are therefore written
// without their empty fields.
type restCodec struct {
	*vanguard.JSONCodec

	errors *vanguard.JSONCodec
}

// newRESTCodec returns the REST codec, resolving types such as an error's details with resolver.
func newRESTCodec(resolver connectproto.TypeResolver) vanguard.RESTCodec {
	errors := vanguard.NewJSONCodec(resolver)
	errors.MarshalOptions.EmitUnpopulated = false

	return &restCodec{JSONCodec: vanguard.NewJSONCodec(resolver), errors: errors}
}

// MarshalWrite encodes msg to dst. Vanguard writes every REST error as a google.rpc.Status, and no RPC returns one,
// so a Status is always an error body.
func (c *restCodec) MarshalWrite(ctx context.Context, dst io.Writer, msg any) error {
	if _, isError := msg.(*status.Status); isError {
		return c.errors.MarshalWrite(ctx, dst, msg) //nolint:wrapcheck // The codec's errors are passed on as they are.
	}

	return c.JSONCodec.MarshalWrite(ctx, dst, msg) //nolint:wrapcheck // As above.
}
