package repository

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
)

const (
	// pageTokenVersion is the layout of the page tokens this code issues and accepts.
	pageTokenVersion = 1
	// filterDigestSize is how many bytes of the filters' SHA-256 a page token keeps: enough to tell listings apart.
	filterDigestSize = 16
)

// filterDigest identifies a listing by its kind and filter values.
func filterDigest(kind string, filters ...string) []byte {
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.Join(filters, "\x00")))

	return sum[:filterDigestSize]
}

// encodePageToken returns the opaque token for the page after the row whose sort key is (afterTime, afterID).
func encodePageToken(digest []byte, afterTime *timestamppb.Timestamp, afterID string) string {
	token := &storagev1.PageToken{
		Version:      pageTokenVersion,
		FilterDigest: digest,
		AfterTime:    afterTime,
		AfterId:      afterID,
	}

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

	if token.GetVersion() != pageTokenVersion {
		return nil, fmt.Errorf("%w: version %d is not supported", ErrInvalidPageToken, token.GetVersion())
	}

	if !bytes.Equal(token.GetFilterDigest(), digest) {
		return nil, fmt.Errorf("%w: it was issued for different filters", ErrInvalidPageToken)
	}

	// Checked here, so a crafted position is the caller's error, not a failed query.
	if token.GetAfterTime() == nil || token.GetAfterTime().CheckValid() != nil {
		return nil, fmt.Errorf("%w: it has no valid sort time", ErrInvalidPageToken)
	}

	if _, err := uuid.Parse(token.GetAfterId()); err != nil {
		return nil, fmt.Errorf("%w: its position is not an ID: %w", ErrInvalidPageToken, err)
	}

	return &token, nil
}
