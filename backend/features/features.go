// Package features holds switches for parts of the product that are built but turned off.
package features

import (
	"os"
	"strings"
)

// Tax says whether tax calculations and their screens, cards and agent tool are on. Off unless
// TAX_FEATURES is "on" (Kairav, 2026-12-14: tax is set aside for now). With it off, the inputs a CA
// needs (holdings, sales, dividends, AIS, the capital-gains data pack) are still collected and shown.
func Tax() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TAX_FEATURES")), "on")
}

// TaxCardKinds are the inbox kinds that only exist for tax calculations.
var TaxCardKinds = map[string]bool{"advance_tax": true, "tax_harvest": true, "tax_rules": true}
