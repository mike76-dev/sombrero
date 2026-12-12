package service

import (
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/mike76-dev/sombrero/stores"
)

// TaxRule decides what an invoice charges in tax, from the configured rates and
// notes alone: the code knows no law of any one country.
type TaxRule stores.TaxConfig

// taxIDPattern is the shape of a tax ID of the business area: the country's code
// and two to twelve letters or digits.
var taxIDPattern = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{2,12}$`)

// businessTaxID reports whether the tax ID is one of the country's, as the zero
// rate between businesses needs; Greece's IDs carry EL for GR.
func businessTaxID(country, taxID string) bool {
	id := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(taxID, " ", ""), "-", ""))
	if !taxIDPattern.MatchString(id) {
		return false
	}
	prefix := id[:2]
	return prefix == country || (country == "GR" && prefix == "EL")
}

// Apply returns the rate, in hundredths of a percent, and the note to print for
// a renter in the country with the tax ID, which may be empty.
func (t TaxRule) Apply(country, taxID string) (rate int, note string) {
	if t.Exempt {
		return 0, t.ExemptNote
	}
	country = strings.ToUpper(country)
	if businessTaxID(country, taxID) && country != t.Home && slices.Contains(t.BusinessArea, country) {
		return 0, t.BusinessNote
	}
	percent, ok := t.Rates[country]
	switch {
	case ok:
		return int(math.Round(percent * 100)), ""
	case t.OtherRate != nil:
		return int(math.Round(*t.OtherRate * 100)), t.OtherNote
	default:
		return int(math.Round(t.Rates[t.Home] * 100)), ""
	}
}

// Tax is what the rule charges a renter in the country, with or without a tax ID.
func (s *Service) Tax(country, taxID string) (rate int, note string) {
	return TaxRule(s.cfg.Billing.Tax).Apply(country, taxID)
}

// taxOn is the tax on the net amount at the rate, rounded half up.
func taxOn(net int64, rate int) int64 {
	return (net*int64(rate) + 5000) / 10000
}
