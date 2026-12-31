package config

import (
	"testing"

	"sermo/internal/checks"
)

func TestSingleShotCheckValidatorsMatchRegistry(t *testing.T) {
	for checkType, validate := range singleShotCheckValidators {
		if !checks.IsSingleShotType(checkType) {
			t.Errorf("field validator references unknown built-in check type %q", checkType)
		}
		if validate == nil {
			t.Errorf("field validator for %q is nil", checkType)
		}
	}
}
