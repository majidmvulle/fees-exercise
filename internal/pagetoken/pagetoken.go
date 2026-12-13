// Package pagetoken encodes and checks the opaque next_page_token of the list RPCs. A listing can be served partly by
// the bill workflows and partly by Postgres, so both use the same tokens.
package pagetoken

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
)

const (
	// version is the layout of the page tokens this code issues and accepts.
	version = 1
	// filterDigestSize is how many bytes of the filters' SHA-256 a page token keeps: enough to tell listings apart.
	filterDigestSize = 16
)

// ErrInvalid is returned for a page token that is malformed or was issued for different filters.
var ErrInvalid = errors.New("invalid page token")

// ForBills identifies a ListBills listing by its filters.
func ForBills(request *feesv1.ListBillsRequest) []byte {
	return digest("bills", request.GetCustomerId(), request.GetStatus().String(), request.GetCurrencyCode())
}

// ForLineItems identifies a ListBillLineItems listing by its bill.
func ForLineItems(billID string) []byte {
	return digest("line_items", billID)
}

// After returns the token for the page after the row whose sort key is (afterTime, afterID).
func After(filters []byte, afterTime *timestamppb.Timestamp, afterID string) *storagev1.PageToken {
	return &storagev1.PageToken{FilterDigest: filters, AfterTime: afterTime, AfterId: afterID}
}

// Encode returns the opaque form of a token.
func Encode(token *storagev1.PageToken) string {
	versioned := proto.CloneOf(token)
	versioned.Version = version

	encoded, err := proto.Marshal(versioned)
	if err != nil {
		// Marshalling a message with only scalar, bytes and timestamp fields cannot fail.
		panic(fmt.Sprintf("encoding a page token: %v", err))
	}

	return base64.RawURLEncoding.EncodeToString(encoded)
}

// Decode returns the token a client sent, or nil for the first page. A token that is malformed, was issued for other
// filters, or holds an invalid position is ErrInvalid.
func Decode(encoded string, filters []byte) (*storagev1.PageToken, error) {
	if encoded == "" {
		return nil, nil //nolint:nilnil // No token means the first page, which is not an error.
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	var token storagev1.PageToken
	if err := proto.Unmarshal(raw, &token); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if token.GetVersion() != version {
		return nil, fmt.Errorf("%w: version %d is not supported", ErrInvalid, token.GetVersion())
	}

	if !bytes.Equal(token.GetFilterDigest(), filters) {
		return nil, fmt.Errorf("%w: it was issued for different filters", ErrInvalid)
	}

	if err := checkPosition(&token); err != nil {
		return nil, err
	}

	return &token, nil
}

// HasPosition reports whether a token continues after a row, rather than starting a listing or a part of one.
func HasPosition(token *storagev1.PageToken) bool {
	return token.GetAfterTime() != nil
}

// checkPosition checks that a token says where to continue in exactly one way. Checked here, so a crafted position is
// the caller's error, not a failed query.
func checkPosition(token *storagev1.PageToken) error {
	positions := 0

	if HasPosition(token) {
		positions++

		if token.GetAfterTime().CheckValid() != nil {
			return fmt.Errorf("%w: it has no valid sort time", ErrInvalid)
		}

		if _, err := uuid.Parse(token.GetAfterId()); err != nil {
			return fmt.Errorf("%w: its position is not an ID: %w", ErrInvalid, err)
		}
	}

	if len(token.GetRunningPageToken()) > 0 {
		positions++
	}

	if token.GetStored() {
		positions++
	}

	if positions != 1 {
		return fmt.Errorf("%w: it does not say where to continue", ErrInvalid)
	}

	return nil
}

// digest identifies a listing by its kind and filter values.
func digest(kind string, filters ...string) []byte {
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.Join(filters, "\x00")))

	return sum[:filterDigestSize]
}
