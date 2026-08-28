package metering

import "github.com/3dl-dev/freerouter/metering/internal/budget"

// Money is int64 micro-USD (1 USD = 1e6 µUSD) everywhere in the library — the exact
// integer representation the ledger, budgets, and reservations share. These are the
// only conversion primitives; nothing computes cost in floats past the price step.

// USDToMicro converts a USD float to µUSD. Negative values convert to 0.
func USDToMicro(usd float64) int64 { return budget.USDToMicro(usd) }

// MicroToUSD converts µUSD back to a USD float.
func MicroToUSD(micro int64) float64 { return budget.MicroToUSD(micro) }
