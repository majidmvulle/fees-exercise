package workflow

import "unicode/utf8"

// lineItemOverheadBytes bounds everything in a line item's ProtoJSON except its idempotency key and description:
// field names, two UUIDs, the amount at its widest, the timestamp, punctuation and the whitespace ProtoJSON may add.
const lineItemOverheadBytes = 512

// lineItemSizeBound returns an upper bound of a line item's size in ProtoJSON, which is how Temporal encodes it.
//
// It is computed, not measured: ProtoJSON varies its whitespace from run to run on purpose, and a measured size could
// accept an item on one run and reject it on replay.
func lineItemSizeBound(idempotencyKey, description string) int64 {
	return lineItemOverheadBytes + jsonStringBound(idempotencyKey) + jsonStringBound(description)
}

// jsonStringBound returns an upper bound of a string's size inside a JSON string literal. Control characters and
// the line and paragraph separators may be written as six-byte \uXXXX escapes, quotes and backslashes as two bytes.
func jsonStringBound(text string) int64 {
	var size int64

	for _, char := range text {
		switch {
		case char < ' ', char == '\x7f', char == '\u2028', char == '\u2029':
			size += 6
		case char == '"', char == '\\':
			size += 2
		default:
			size += int64(utf8.RuneLen(char))
		}
	}

	return size
}
