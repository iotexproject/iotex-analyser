// Package citest tells test setup code whether it runs under CI.
package citest

import (
	"os"
	"strconv"
)

// Required reports whether the test fixtures are mandatory. CI sets CI=true
// (GitHub Actions does by default); a fixture that cannot start there must fail
// the run instead of silently skipping the DB tests. Locally the variable is
// unset, so the tests skip when the fixture is unavailable.
func Required() bool {
	v, err := strconv.ParseBool(os.Getenv("CI"))
	return err == nil && v
}
