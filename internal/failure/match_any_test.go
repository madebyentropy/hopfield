package failure

import (
	"errors"
	"fmt"
	"testing"
)

func TestOnlyAnyRequiresEveryCauseInTheExplicitSet(t *testing.T) {
	denied := errors.New("denied")
	authority := errors.New("authority denied")
	independent := errors.New("independent cleanup failure")
	known := []error{denied, authority}
	for _, test := range []struct {
		name    string
		err     error
		targets []error
		want    bool
	}{
		{"nil is not a denial", nil, known, false},
		{"one known", denied, known, true},
		{"other known", authority, known, true},
		{"wrapped known", fmt.Errorf("operation: %w", denied), known, true},
		{"related denials", errors.Join(denied, authority), known, true},
		{"nested related denials", fmt.Errorf("operation: %w", errors.Join(authority, fmt.Errorf("member: %w", denied))), known, true},
		{"unknown", independent, known, false},
		{"joined independent", errors.Join(denied, independent), known, false},
		{"nested independent", fmt.Errorf("operation: %w", errors.Join(denied, authority, independent)), known, false},
		{"inner independent", errors.Join(authority, fmt.Errorf("member: %w", errors.Join(denied, independent))), known, false},
		{"no allowed causes", denied, nil, false},
		{"empty set with nil", nil, nil, false},
		{"explicit nil", nil, []error{nil}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := OnlyAny(test.err, test.targets...); got != test.want {
				t.Fatal("cause-set matching accepted an independent cause or rejected a known combination", got, test.want)
			}
		})
	}
}
