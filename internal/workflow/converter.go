package workflow

import "go.temporal.io/sdk/converter"

// dataConverter is Temporal's default converter, except that it ignores unknown ProtoJSON fields, so an older build
// can still read a newer build's payloads during a rolling deploy or after a rollback.
var dataConverter = converter.NewCompositeDataConverter(
	converter.NewNilPayloadConverter(),
	converter.NewByteSlicePayloadConverter(),
	converter.NewProtoJSONPayloadConverterWithOptions(converter.ProtoJSONPayloadConverterOptions{
		AllowUnknownFields: true,
	}),
	converter.NewProtoPayloadConverter(),
	converter.NewJSONPayloadConverter(),
)

// DataConverter is the converter every Temporal client, worker and replayer of the service uses.
func DataConverter() converter.DataConverter {
	return dataConverter
}
