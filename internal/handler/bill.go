// Package handler serves the Fees API: it converts protobuf messages to and from domain models and
// maps domain errors to Connect codes. It holds no business logic.
package handler

import (
	"github.com/majidmvulle/fees-exercise/gen/go/fees/v1/feesv1connect"
)

// BillHandler serves fees.v1.BillService. Until the service layer exists, every RPC answers
// Unimplemented.
type BillHandler struct {
	feesv1connect.UnimplementedBillServiceHandler
}

// NewBillHandler returns a BillHandler.
func NewBillHandler() *BillHandler {
	return &BillHandler{}
}
