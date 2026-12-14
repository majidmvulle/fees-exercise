package money_test

import (
	"maps"
	"regexp"
	"slices"
	"testing"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

// quotedCurrency matches a currency code quoted in a CEL expression.
var quotedCurrency = regexp.MustCompile(`'([A-Z]{3})'`)

// TestSupportedCurrencies_MatchTheContract fails when a currency is added to or removed from the protos' validation
// rules or the minor-unit table without the other.
func TestSupportedCurrencies_MatchTheContract(t *testing.T) {
	t.Parallel()

	want := make([]string, 0, len(money.SupportedCurrencies()))
	for _, currency := range money.SupportedCurrencies() {
		want = append(want, currency.String())
	}

	rules := currencyCodeRules(feesv1.File_fees_v1_bill_service_proto.Messages())
	if len(rules) == 0 {
		t.Fatal("found no currency rule; the test would check nothing")
	}

	for field, allowed := range rules {
		if got := slices.Sorted(slices.Values(allowed)); !slices.Equal(got, want) {
			t.Errorf("%s allows %v, but models supports %v", field, got, want)
		}
	}
}

// currencyCodeRules returns the currencies each currency rule in messages, and the messages nested in them, allows,
// keyed by the field's full name: a currency_code field's `in` list, or a Money field's currency_supported rule.
func currencyCodeRules(messages protoreflect.MessageDescriptors) map[protoreflect.FullName][]string {
	rules := map[protoreflect.FullName][]string{}

	for i := range messages.Len() {
		message := messages.Get(i)

		for j := range message.Fields().Len() {
			if field := message.Fields().Get(j); len(allowedCurrencies(field)) > 0 {
				rules[field.FullName()] = allowedCurrencies(field)
			}
		}

		maps.Copy(rules, currencyCodeRules(message.Messages()))
	}

	return rules
}

// allowedCurrencies returns the currencies the field's currency rule allows, or nil when it has none.
func allowedCurrencies(field protoreflect.FieldDescriptor) []string {
	if field.Name() == "currency_code" {
		return stringInRule(field)
	}

	return currencySupportedRule(field)
}

// currencySupportedRule returns the currencies quoted in the field's currency_supported CEL rule, or nil.
func currencySupportedRule(field protoreflect.FieldDescriptor) []string {
	fieldRules, ok := proto.GetExtension(field.Options(), validate.E_Field).(*validate.FieldRules)
	if !ok {
		return nil
	}

	for _, rule := range fieldRules.GetCel() {
		if rule.GetId() != "currency_supported" {
			continue
		}

		var allowed []string
		for _, match := range quotedCurrency.FindAllStringSubmatch(rule.GetExpression(), -1) {
			allowed = append(allowed, match[1])
		}

		return allowed
	}

	return nil
}

// stringInRule returns the field's protovalidate string `in` list, or nil when it has none.
func stringInRule(field protoreflect.FieldDescriptor) []string {
	fieldRules, ok := proto.GetExtension(field.Options(), validate.E_Field).(*validate.FieldRules)
	if !ok {
		return nil
	}

	return fieldRules.GetString().GetIn()
}
