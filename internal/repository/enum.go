package repository

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
)

// enumKey returns the key option of an enum value, as stored in its column. The zero value has no key and is
// stored as NULL.
func enumKey(value protoreflect.Enum) (*string, error) {
	if value.Number() == 0 {
		return nil, nil //nolint:nilnil // NULL is the stored form of the zero value, not an error.
	}

	valueDesc := value.Descriptor().Values().ByNumber(value.Number())
	if valueDesc == nil {
		return nil, fmt.Errorf("%s has no value %d", value.Descriptor().FullName(), value.Number())
	}

	key, ok := proto.GetExtension(valueDesc.Options(), feesv1.E_Key).(string)
	if !ok || key == "" {
		return nil, fmt.Errorf("%s has no key option", valueDesc.FullName())
	}

	return &key, nil
}

// enumFromKey returns the value of E whose key option is key. NULL is the zero value.
func enumFromKey[E protoreflect.Enum](key *string) (E, error) {
	var zero E
	if key == nil {
		return zero, nil
	}

	values := zero.Descriptor().Values()
	for i := range values.Len() {
		valueDesc := values.Get(i)

		if candidate, ok := proto.GetExtension(valueDesc.Options(), feesv1.E_Key).(string); ok && candidate == *key {
			value, ok := zero.Type().New(valueDesc.Number()).(E)
			if !ok {
				return zero, fmt.Errorf("%s: unexpected Go type", valueDesc.FullName())
			}

			return value, nil
		}
	}

	return zero, fmt.Errorf("%s has no value with key %q", zero.Descriptor().FullName(), *key)
}
