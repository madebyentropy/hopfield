package state

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type commonOperationLockTransaction struct {
	pgx.Tx
	keys    []string
	failure error
}

func (tx *commonOperationLockTransaction) Exec(_ context.Context, _ string, arguments ...any) (pgconn.CommandTag, error) {
	tx.keys = append(tx.keys, arguments[0].(string))
	return pgconn.CommandTag{}, tx.failure
}

func TestCommonOperationClaimNamesTakeAncestorsBeforeChildren(t *testing.T) {
	input := []string{"b.parent.example.test", "", "parent.example.test", "a.parent.example.test", "parent.example.test"}
	original := slices.Clone(input)
	tx := &commonOperationLockTransaction{}
	if err := lockServiceClaimNames(t.Context(), tx, input...); err != nil {
		t.Fatal(err)
	}
	want := []string{"parent.example.test", "a.parent.example.test", "b.parent.example.test"}
	if !reflect.DeepEqual(tx.keys, want) || !reflect.DeepEqual(input, original) {
		t.Fatal("name ordering changed, repeated a claim, or mutated the caller", tx.keys, input)
	}
}

func TestCommonOperationReservationsDoNotAliasTupleSeparators(t *testing.T) {
	tx := &commonOperationLockTransaction{}
	for _, parts := range [][]string{{"a/b", "c"}, {"a", "b/c"}, {"a", "b", "c"}, {"a\"b", "c"}} {
		if err := lockCommonOperation(t.Context(), tx, "request", parts...); err != nil {
			t.Fatal(err)
		}
	}
	unique := map[string]bool{}
	for _, key := range tx.keys {
		if unique[key] {
			t.Fatal("different authority reservations used the same key", tx.keys)
		}
		unique[key] = true
	}
}

func TestCommonOperationClaimLockFailureStopsBeforeAnotherName(t *testing.T) {
	failure := errors.New("lock canceled")
	tx := &commonOperationLockTransaction{failure: failure}
	if err := lockServiceClaimNames(t.Context(), tx, "child.parent.example.test", "parent.example.test"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tx.keys, []string{"parent.example.test"}) {
		t.Fatal("continued after an unsuccessful authority reservation", tx.keys)
	}
}
