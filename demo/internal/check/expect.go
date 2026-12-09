package check

import "fmt"

// Expectations accepted by the checker and the scenario driver.
const (
	ExpectAny        = "any"
	ExpectViolations = "violations"
	ExpectClean      = "clean"
)

// ValidateExpect rejects unknown expectations.
func ValidateExpect(e string) error {
	switch e {
	case ExpectAny, ExpectViolations, ExpectClean:
		return nil
	default:
		return fmt.Errorf("unknown expectation %q, want any, violations or clean", e)
	}
}

// Meets reports whether r matches the expectation.
func Meets(r Report, expect string) bool {
	switch expect {
	case ExpectViolations:
		return r.Violations > 0
	case ExpectClean:
		return r.Violations == 0
	default:
		return true
	}
}
