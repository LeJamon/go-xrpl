package handlers

import (
	"encoding/json"
	"math"
	"testing"
)

func TestAggregatePriceValidUIntCategories(t *testing.T) {
	valid := []struct {
		input string
		want  uint32
	}{
		{input: `0`, want: 0},
		{input: `-0`, want: 0},
		{input: `4294967295`, want: 4294967295},
		{input: `"42"`, want: 42},
		{input: `"+42"`, want: 42},
	}
	for _, test := range valid {
		got, err := parseUintParam(json.RawMessage(test.input))
		if err != nil {
			t.Fatalf("parseUintParam(%s): %v", test.input, err)
		}
		if got != test.want {
			t.Fatalf("parseUintParam(%s) = %d, want %d", test.input, got, test.want)
		}
	}

	for _, input := range []string{
		`1.0`, `1e0`, `-1`, `4294967296`, `""`, `"1.0"`, `"-0"`, `null`, `true`,
	} {
		if _, err := parseUintParam(json.RawMessage(input)); err == nil {
			t.Fatalf("parseUintParam(%s) succeeded", input)
		}
	}
}

func TestAggregatePriceSTAmountAndNumberStats(t *testing.T) {
	prices := make([]aggregatePricePoint, 0, 10)
	for value := int64(740); value < 750; value++ {
		prices = append(prices, aggregatePricePoint{price: newAggregatePriceAmount(value, -1)})
	}

	mean, standardDeviation := aggregatePriceStats(prices)
	if got := mean.text(); got != "74.45" {
		t.Fatalf("mean = %s, want 74.45", got)
	}
	if got := standardDeviation.String(); got != "0.3027650354097491666" {
		t.Fatalf("standard deviation = %s, want 0.3027650354097491666", got)
	}
	if got := aggregatePriceMedian(prices).text(); got != "74.45" {
		t.Fatalf("median = %s, want 74.45", got)
	}

	trimmedMean, trimmedStandardDeviation := aggregatePriceStats(prices[2:8])
	if got := trimmedMean.text(); got != "74.45" {
		t.Fatalf("trimmed mean = %s, want 74.45", got)
	}
	if got := trimmedStandardDeviation.String(); got != "0.1870828693386970693" {
		t.Fatalf("trimmed standard deviation = %s, want 0.1870828693386970693", got)
	}
}

func TestAggregatePriceSignedBoundaries(t *testing.T) {
	tests := []struct {
		name     string
		price    uint64
		scale    int
		want     string
		wantSign int
	}{
		{name: "max int64", price: math.MaxInt64, want: "9223372036854776e3", wantSign: 1},
		{name: "max int64 plus one", price: uint64(math.MaxInt64) + 1, want: "-9223372036854776e3", wantSign: -1},
		{name: "max uint64", price: math.MaxUint64, want: "-1", wantSign: -1},
		{name: "minimum STAmount exponent", price: math.MaxUint64, scale: 81, want: "-1000000000000000e-96", wantSign: -1},
		{name: "below minimum STAmount exponent", price: math.MaxUint64, scale: 82, want: "0", wantSign: 0},
		{name: "max scale underflows STAmount", price: math.MaxUint64, scale: 255, want: "0", wantSign: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			amount := aggregatePriceFromLedger(test.price, -test.scale)
			if got := amount.text(); got != test.want {
				t.Fatalf("price = %s, want %s", got, test.want)
			}
			if got := amount.number.Signum(); got != test.wantSign {
				t.Fatalf("sign = %d, want %d", got, test.wantSign)
			}
		})
	}
}

func TestAggregatePriceSignedStats(t *testing.T) {
	prices := []aggregatePricePoint{
		{price: aggregatePriceFromLedger(uint64(math.MaxInt64)+1, 0)},
		{price: aggregatePriceFromLedger(math.MaxInt64, 0)},
	}

	mean, standardDeviation := aggregatePriceStats(prices)
	if got := mean.text(); got != "0" {
		t.Fatalf("mean = %s, want 0", got)
	}
	if got := standardDeviation.String(); got != "1304381782533278248e1" {
		t.Fatalf("standard deviation = %s, want 1304381782533278248e1", got)
	}
	if got := aggregatePriceMedian(prices).text(); got != "0" {
		t.Fatalf("median = %s, want 0", got)
	}
}

func TestAggregatePriceTextKeepsSTAmountMantissa(t *testing.T) {
	tests := []struct {
		name  string
		price aggregatePriceAmount
		want  string
	}{
		{name: "large whole price", price: aggregatePriceFromLedger(1_000_000_000_000, 0), want: "1000000000000000e-3"},
		{name: "small price", price: aggregatePriceFromLedger(1, -11), want: "1000000000000000e-26"},
		{name: "large mean", price: aggregatePriceFromLedger(1_000_000_000_000_500, -3), want: "1000000000000500e-3"},
		{name: "decimal range", price: aggregatePriceFromLedger(1_234_500, -4), want: "123.45"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.price.text(); got != test.want {
				t.Fatalf("text = %s, want %s", got, test.want)
			}
		})
	}

	prices := []aggregatePricePoint{
		{price: aggregatePriceFromLedger(1_000_000_000_000, 0)},
		{price: aggregatePriceFromLedger(7, 0)},
	}
	mean, _ := aggregatePriceStats(prices)
	if got := mean.text(); got != "5000000000035000e-4" {
		t.Fatalf("mean = %s, want 5000000000035000e-4", got)
	}
}
