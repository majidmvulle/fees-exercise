package repository

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
)

// filterDigestSize is how many bytes of the filters' SHA-256 a page token keeps: enough to tell listings apart.
const filterDigestSize = 16

// filterDigest identifies a listing by its kind and filter values.
func filterDigest(kind string, filters ...string) []byte {
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.Join(filters, "\x00")))

	return sum[:filterDigestSize]
}

// encodePageToken returns the opaque token for the page after the row at afterPeriodStart and afterID.
func encodePageToken(digest []byte, afterPeriodStart *timestamppb.Timestamp, afterID string) string {
	token := &storagev1.PageToken{FilterDigest: digest, AfterPeriodStartAt: afterPeriodStart, AfterId: afterID}

	encoded, err := proto.Marshal(token)
	if err != nil {
		// Marshalling a message with only scalar and timestamp fields cannot fail.
		panic(fmt.Sprintf("encoding a page token: %v", err))
	}

	return base64.RawURLEncoding.EncodeToString(encoded)
}

// decodePageToken returns the position a page token continues from, or nil for the first page. A token that is
// malformed or was issued for other filters is ErrInvalidPageToken.
func decodePageToken(encoded string, digest []byte) (*storagev1.PageToken, error) {
	if encoded == "" {
		return nil, nil //nolint:nilnil // No token means the first page, which is not an error.
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPageToken, err)
	}

	var token storagev1.PageToken
	if err := proto.Unmarshal(raw, &token); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPageToken, err)
	}

	if !bytes.Equal(token.GetFilterDigest(), digest) {
		return nil, fmt.Errorf("%w: it was issued for different filters", ErrInvalidPageToken)
	}

	if token.GetAfterId() == "" {
		return nil, fmt.Errorf("%w: it has no position", ErrInvalidPageToken)
	}

	return &token, nil
}
