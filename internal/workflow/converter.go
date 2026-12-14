package workflow

import "go.temporal.io/sdk/converter"

// dataConverter is Temporal's default data converter with one change: ProtoJSON payloads may carry fields this build
// doesn't know, which it ignores instead of failing.
//
// Workflow inputs, Update arguments and results, and the memo are protobuf messages, stored as ProtoJSON, which names
// fields rather than numbering them. When a field is added, a worker or API built before it reads payloads that
// carry it: during a rolling deploy, or after a rollback while bills started on the newer build are still open. The
// default converter rejects them, so those bills would stop on the older build. Ignoring the field is what protobuf
// does for binary messages, and the reason a field may be added without breaking older readers.
//
// The payload converters are the default's, in its order: the first that accepts a value encodes it, and each payload
// names its encoding, so either proto converter decodes what the other wrote.
var dataConverter = converter.NewCompositeDataConverter(
	converter.NewNilPayloadConverter(),
	converter.NewByteSlicePayloadConverter(),
	converter.NewProtoJSONPayloadConverterWithOptions(converter.ProtoJSONPayloadConverterOptions{
		AllowUnknownFields: true,
	}),
	converter.NewProtoPayloadConverter(),
	converter.NewJSONPayloadConverter(),
)

// DataConverter returns the data converter every Temporal client, worker and replayer of the service uses.
func DataConverter() converter.DataConverter {
	return dataConverter
}
