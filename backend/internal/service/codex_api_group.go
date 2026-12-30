package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
)

// CodexAPIGroupAccounts inspects all members, including disabled accounts, so
// disabling a dedicated account cannot switch the group's protocol behavior.
// Codex API accounts come first, in serving order, then the backups.
func (s *OpenAIGatewayService) CodexAPIGroupAccounts(ctx context.Context, groupID int64) ([]Account, bool, error) {
	members, err := s.accountRepo.ListAllWithFilters(ctx, "", "", "", "", groupID, "")
	if err != nil {
		return nil, false, err
	}
	dedicated := false
	for i := range members {
		dedicated = dedicated || members[i].IsCodexAPI()
	}
	if !dedicated {
		return nil, false, nil
	}
	for i := range members {
		if !members[i].IsCodexAPI() && !members[i].IsCodexAPIBackup() {
			return nil, true, fmt.Errorf("codex API group contains other account types")
		}
	}
	sort.SliceStable(members, func(i, j int) bool {
		if members[i].IsCodexAPI() != members[j].IsCodexAPI() {
			return members[i].IsCodexAPI()
		}
		a, b := codexAPIMembershipPriority(members[i], groupID), codexAPIMembershipPriority(members[j], groupID)
		if a != b {
			return a < b
		}
		if members[i].Priority != members[j].Priority {
			return members[i].Priority < members[j].Priority
		}
		// The repository lists members in no fixed order; tied accounts must
		// keep their places from one request to the next.
		return members[i].ID < members[j].ID
	})
	return members, true, nil
}

// SplitCodexAPIBackups separates the Codex API accounts from their backups and
// reports whether one of the backups can take a request.
func SplitCodexAPIBackups(members []Account) ([]Account, bool) {
	accounts := members
	backup := false
	for i := range members {
		if members[i].IsCodexAPI() {
			continue
		}
		if len(accounts) == len(members) {
			accounts = members[:i]
		}
		backup = backup || members[i].IsSchedulable() && !members[i].IsQuotaExceeded()
	}
	return accounts, backup
}

func codexAPIMembershipPriority(account Account, groupID int64) int {
	for _, membership := range account.AccountGroups {
		if membership.GroupID == groupID {
			return membership.Priority
		}
	}
	return 0
}

// SpreadCodexAPIAccounts takes the accounts in serving order. When several that
// can serve are tied for first place, it moves the one the session hashes to to
// the front, so sessions divide among them and each keeps its account.
func SpreadCodexAPIAccounts(accounts []Account, groupID int64, session string) []Account {
	if session == "" {
		return accounts
	}
	var tied []int
	for i := range accounts {
		if !accounts[i].IsSchedulable() || accounts[i].IsQuotaExceeded() {
			continue
		}
		if len(tied) > 0 {
			first := accounts[tied[0]]
			if codexAPIMembershipPriority(accounts[i], groupID) != codexAPIMembershipPriority(first, groupID) || accounts[i].Priority != first.Priority {
				break
			}
		}
		tied = append(tied, i)
	}
	if len(tied) < 2 {
		return accounts
	}
	sum := sha256.Sum256([]byte(session))
	pick := tied[binary.BigEndian.Uint64(sum[:8])%uint64(len(tied))]
	spread := append([]Account{accounts[pick]}, accounts[:pick]...)
	return append(spread, accounts[pick+1:]...)
}
