// Package server assembles the fees service's HTTP handler: one Connect server carrying BillService, gRPC
// health and gRPC reflection, served over Connect, gRPC and gRPC-Web on the RPC paths and over REST on the
// google.api.http paths.
package server

import (
	"fmt"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/grpchealth/v2"
	"connectrpc.com/grpcreflect/v2"
	"connectrpc.com/validate"
	"connectrpc.com/vanguard"

	"github.com/majidmvulle/fees-exercise/gen/go/fees/v1/feesv1connect"
)

//go:generate go tool mockgen -destination=mocks_bill_service_handler_test.go -package=server_test github.com/majidmvulle/fees-exercise/gen/go/fees/v1/feesv1connect BillServiceHandler

// NewMux serves billService on every protocol. Requests are validated against the contract's protovalidate
// rules before they reach billService, whichever protocol they arrive on.
func NewMux(billService feesv1connect.BillServiceHandler) (*http.ServeMux, error) {
	server := connect.NewServer(validate.NewServerInterceptor())
	feesv1connect.RegisterBillServiceHandler(server, billService)
	grpchealth.Register(server, grpchealth.NewStaticChecker(feesv1connect.BillServiceName))
	grpcreflect.Register(server)

	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)

	if err := vanguard.Mount(mux, server); err != nil {
		return nil, fmt.Errorf("mounting REST routes: %w", err)
	}

	return mux, nil
}
