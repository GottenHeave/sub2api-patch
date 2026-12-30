package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

type codexAPIGroupRepo struct {
	AccountRepository
	members []Account
}

func (r codexAPIGroupRepo) ListAllWithFilters(_ context.Context, _, _, status, _ string, _ int64, _ string) ([]Account, error) {
	var members []Account
	for _, member := range r.members {
		if status == "" || member.Status == status {
			members = append(members, member)
		}
	}
	return members, nil
}

func TestCodexAPIGroupAccounts(t *testing.T) {
	dedicated := Account{Platform: PlatformOpenAI, Type: AccountTypeCodexAPI, Status: "disabled"}
	ordinary := Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	for _, test := range []struct {
		name               string
		members            []Account
		dedicated, invalid bool
	}{
		{"ordinary", []Account{ordinary}, false, false},
		{"empty", nil, false, false},
		{"disabled dedicated", []Account{dedicated}, true, false},
		{"with a backup", []Account{dedicated, ordinary}, true, false},
		{"mixed", []Account{dedicated, {Platform: PlatformOpenAI, Type: AccountTypeOAuth}}, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &OpenAIGatewayService{accountRepo: codexAPIGroupRepo{members: test.members}}
			_, mode, err := s.CodexAPIGroupAccounts(context.Background(), 1)
			require.Equal(t, test.dedicated, mode)
			if test.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCodexAPIGroupPutsBackupsLast(t *testing.T) {
	backup := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}
	codex := Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeCodexAPI, Priority: 10}
	s := &OpenAIGatewayService{accountRepo: codexAPIGroupRepo{members: []Account{backup, codex}}}
	members, _, err := s.CodexAPIGroupAccounts(context.Background(), 7)
	require.NoError(t, err)

	accounts, usable := SplitCodexAPIBackups(members)

	require.True(t, usable)
	require.Len(t, accounts, 1)
	require.Equal(t, codex.ID, accounts[0].ID)
	backup.Schedulable = false
	_, usable = SplitCodexAPIBackups([]Account{codex, backup})
	require.False(t, usable)
}

func TestCodexAPIGroupUsesMembershipPriority(t *testing.T) {
	first := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeCodexAPI, Priority: 1, AccountGroups: []AccountGroup{{GroupID: 7, Priority: 10}}}
	second := Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeCodexAPI, Priority: 10, AccountGroups: []AccountGroup{{GroupID: 7, Priority: 1}}}
	s := &OpenAIGatewayService{accountRepo: codexAPIGroupRepo{members: []Account{first, second}}}
	members, _, err := s.CodexAPIGroupAccounts(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, second.ID, members[0].ID)
}

func TestSpreadCodexAPIAccounts(t *testing.T) {
	account := func(id int64, priority int, schedulable bool) Account {
		return Account{ID: id, Status: StatusActive, Schedulable: schedulable, Priority: priority}
	}
	accounts := []Account{account(1, 1, false), account(2, 1, true), account(3, 1, true), account(4, 2, true)}
	first := map[int64]int{}
	for i := 0; i < 200; i++ {
		session := fmt.Sprintf("session-%d", i)
		spread := SpreadCodexAPIAccounts(accounts, 7, session)
		require.Len(t, spread, len(accounts))
		require.Equal(t, spread, SpreadCodexAPIAccounts(accounts, 7, session))
		require.Equal(t, int64(4), spread[3].ID)
		first[spread[0].ID]++
	}
	require.Len(t, first, 2)
	require.Greater(t, first[2], 60)
	require.Greater(t, first[3], 60)
	require.Equal(t, accounts, SpreadCodexAPIAccounts(accounts, 7, ""))
	alone := []Account{account(2, 1, true), account(4, 2, true)}
	require.Equal(t, alone, SpreadCodexAPIAccounts(alone, 7, "session-1"))
}

func TestCodexAPIGroupOrdersTiedMembersByID(t *testing.T) {
	member := func(id int64) Account {
		return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeCodexAPI, Priority: 1, AccountGroups: []AccountGroup{{GroupID: 7, Priority: 1}}}
	}
	s := &OpenAIGatewayService{accountRepo: codexAPIGroupRepo{members: []Account{member(3), member(1), member(2)}}}
	members, _, err := s.CodexAPIGroupAccounts(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, []int64{members[0].ID, members[1].ID, members[2].ID})
}
