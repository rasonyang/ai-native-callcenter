// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// #1113: an account that cannot be read back leaves nothing behind.

// failingAccountStore is accountStore with a read of an account that can be
// made to fail.
func failingAccountStore(t *testing.T) (*AccountStore, *testdb.FailingQuery) {
	t.Helper()
	acc := accountStore(t)
	pool, failing := testdb.PoolWithFailingQuery(t, acc.pool.Config().ConnString(), "GetAccount")
	return (&Store{Pool: pool, Queries: queries.New(pool)}).Accounts(), failing
}

func TestAnIdentityThatCannotBeReadBackIsNotKept(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, acc *AccountStore) Account
	}{
		{"no identity yet", func(t *testing.T, acc *AccountStore) Account {
			boss, err := acc.Provision(ctx, newAccount("amy", "ADMIN"))
			if err != nil {
				t.Fatalf("provision: %v", err)
			}
			if _, err := acc.pool.Exec(ctx, `UPDATE users SET role = 'SUPERVISOR' WHERE id = $1`, boss.UserID); err != nil {
				t.Fatalf("promote: %v", err)
			}
			return boss
		}},
		{"an identity without a phone", func(t *testing.T, acc *AccountStore) Account {
			amy, _ := phonelessAccount(t, acc, "amy", "AGENT")
			return amy
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc, failing := failingAccountStore(t)
			before := tc.seed(t, acc)

			failing.Store(true)
			if _, err := acc.EnsureAgentIdentity(ctx, before.UserID, newAccount("amy", "SUPERVISOR")); !errors.Is(err, context.Canceled) {
				t.Fatalf("ensure while the account cannot be read: %v, want the failed read", err)
			}
			failing.Store(false)

			after, err := acc.Get(ctx, before.UserID)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if (after.AgentID == nil) != (before.AgentID == nil) || after.ExtensionNumber != "" {
				t.Errorf("agent %v and phone %q were kept, want agent %v and no phone",
					after.AgentID, after.ExtensionNumber, before.AgentID)
			}
			if n := countExtensions(t, acc); n != 0 {
				t.Errorf("%d phones were left behind", n)
			}

			got, err := acc.EnsureAgentIdentity(ctx, before.UserID, newAccount("amy", "SUPERVISOR"))
			if err != nil || got.AgentID == nil || got.ExtensionNumber == "" {
				t.Errorf("the same call again: agent %v, phone %q, %v", got.AgentID, got.ExtensionNumber, err)
			}
		})
	}
}
