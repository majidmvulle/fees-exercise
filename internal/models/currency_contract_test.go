package models_test

import (
	"maps"
	"slices"
	"testing"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/models"
)

// TestSupportedCurrencies_MatchTheContract fails when a currency is added to or removed from the protos' validation
// rules or the minor-unit table without the other, since the API would then accept a currency the domain can't
// handle, or the reverse.
func TestSupportedCurrencies_MatchTheContract(t *testing.T) {
	t.Parallel()

	want := make([]string, 0, len(models.SupportedCurrencies()))
	for _, currency := range models.SupportedCurrencies() {
		want = append(want, currency.String())
	}

	rules := currencyCodeRules(feesv1.File_fees_v1_bill_service_proto.Messages())
	if len(rules) == 0 {
		t.Fatal("found no currency_code field with an `in` rule; the test would check nothing")
	}

	for field, allowed := range rules {
		if got := slices.Sorted(slices.Values(allowed)); !slices.Equal(got, want) {
			t.Errorf("%s allows %v, but models supports %v", field, got, want)
		}
	}
}

// currencyCodeRules returns the protovalidate `in` list of every currency_code field in messages and the messages
// nested in them, keyed by the field's full name.
func currencyCodeRules(messages protoreflect.MessageDescriptors) map[protoreflect.FullName][]string {
	rules := map[protoreflect.FullName][]string{}

	for i := range messages.Len() {
		message := messages.Get(i)

		if field := message.Fields().ByName("currency_code"); field != nil {
			if allowed := stringInRule(field); len(allowed) > 0 {
				rules[field.FullName()] = allowed
			}
		}

		maps.Copy(rules, currencyCodeRules(message.Messages()))
	}

	return rules
}

// stringInRule returns the field's protovalidate string `in` list, or nil when it has none.
func stringInRule(field protoreflect.FieldDescriptor) []string {
	fieldRules, ok := proto.GetExtension(field.Options(), validate.E_Field).(*validate.FieldRules)
	if !ok {
		return nil
	}

	return fieldRules.GetString().GetIn()
}
