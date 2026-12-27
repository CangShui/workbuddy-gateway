package main

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestNextAccountForPaidModelPrefersHighestQuota(t *testing.T) {
	oldAccounts, oldIndex := accounts, rrIndex
	t.Cleanup(func() {
		accountMu.Lock()
		accounts, rrIndex = oldAccounts, oldIndex
		accountMu.Unlock()
		_ = setModelAccountFilter(nil)
	})
	_ = setModelAccountFilter(nil)
	model := "paid-priority-model"
	newAccount := func(path, edition string, remaining float64) *Account {
		return &Account{
			Path: path, Edition: edition, QuotaKnown: true, QuotaRemaining: remaining,
			Auth:        &StoredAuth{Edition: edition, Auth: StoredTokens{AccessToken: "token"}},
			ModelStates: map[string]*modelRuntimeState{model: {CostClass: modelCostPaid}},
		}
	}
	a := newAccount("a.json", "cn", 100)
	b := newAccount("b.json", "intl", 500)
	c := newAccount("c.json", "cn", 300)
	accountMu.Lock()
	accounts = []*Account{a, b, c}
	rrIndex = 0
	accountMu.Unlock()

	got, _, err := nextAccountForModel(model, nil)
	if err != nil || got != b {
		t.Fatalf("highest remaining quota should be selected, got=%v err=%v", got, err)
	}

	// 消费后最高余额发生变化，下一次应切换到新的最高余额账号。
	b.QuotaRemaining = 100
	got, _, err = nextAccountForModel(model, nil)
	if err != nil || got != c {
		t.Fatalf("scheduler did not follow new highest quota, got=%v err=%v", got, err)
	}
}

func TestPaidQuotaPrioritySkipsCooldownAndReturnsAfterRecovery(t *testing.T) {
	oldAccounts, oldIndex := accounts, rrIndex
	t.Cleanup(func() {
		accountMu.Lock()
		accounts, rrIndex = oldAccounts, oldIndex
		accountMu.Unlock()
	})
	model := "paid-cooldown-priority-model"
	makeAccount := func(path string, quota float64) *Account {
		return &Account{
			Path: path, Edition: "cn", QuotaKnown: true, QuotaRemaining: quota,
			Auth:        &StoredAuth{Edition: "cn", Auth: StoredTokens{AccessToken: "token"}},
			ModelStates: map[string]*modelRuntimeState{model: {CostClass: modelCostPaid}},
		}
	}
	top, other := makeAccount("top.json", 900), makeAccount("other.json", 100)
	accountMu.Lock()
	accounts = []*Account{top, other}
	rrIndex = 0
	top.CooldownUntil = time.Now().Add(time.Minute)
	accountMu.Unlock()
	got, _, err := nextAccountForModel(model, nil)
	if err != nil || got != other {
		t.Fatalf("cooldown highest-quota account should be skipped, got=%v err=%v", got, err)
	}
	accountMu.Lock()
	top.CooldownUntil = time.Now().Add(-time.Minute)
	accountMu.Unlock()
	got, _, err = nextAccountForModel(model, nil)
	if err != nil || got != top {
		t.Fatalf("recovered highest-quota account should regain priority, got=%v err=%v", got, err)
	}
}
func TestSchedulingBalanceAcrossSites(t *testing.T) {
	chdirTemp(t)
	oldAccounts, oldRR := accounts, rrIndex
	oldCatalog, oldProbes, oldUsage := catalogModels, modelProbes, modelRateUsage
	oldRules := modelAccountFilters
	t.Cleanup(func() {
		accounts, rrIndex = oldAccounts, oldRR
		catalogModels, modelProbes, modelRateUsage = oldCatalog, oldProbes, oldUsage
		modelAccountFilters = oldRules
	})
	const model = "balance-test"
	for _, freeSite := range []string{"cn", "intl"} {
		t.Run(freeSite, func(t *testing.T) {
			resetModelsStateT(t)
			_ = setModelAccountFilter(nil)
			paidSite := "cn"
			if freeSite == "cn" {
				paidSite = "intl"
			}
			makeAcc := func(path, site string, q float64) *Account {
				return &Account{Path: path, Auth: &StoredAuth{Edition: site, Auth: StoredTokens{AccessToken: "synthetic"}}, QuotaKnown: true, QuotaRemaining: q}
			}
			free := makeAcc("free.json", freeSite, 1)
			low := makeAcc("low.json", paidSite, 100)
			high := makeAcc("high.json", paidSite, 101)
			accounts = []*Account{low, high, free}
			rrIndex = 0
			check := func(want *Account, skip ...*Account) {
				t.Helper()
				attempted := map[*Account]bool{}
				for _, a := range skip {
					attempted[a] = true
				}
				got, _, err := nextAccountForModel(model, attempted)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("got %s want %s", got.Path, want.Path)
				}
			}
			check(low)
			check(high) // 价格未知
			catalogModels[freeSite] = []catalogModel{{ID: model, HasMultiplier: true, Multiplier: 0}}
			catalogModels[paidSite] = []catalogModel{{ID: model, HasMultiplier: true, Multiplier: 0}}
			check(free)
			check(low) // 两站免费
			catalogModels[paidSite][0].Multiplier = 2
			check(free)
			check(free)
			free.Disabled = true
			check(high)
			check(high)
			check(low, high)
			free.Disabled = false
			if err := setModelAccountFilter(map[string]modelAccountFileConfig{"all": {Blocklist: []string{free.Path}}}); err != nil {
				t.Fatal(err)
			}
			check(high)
			state := modelStateLocked(high, model)
			state.CooldownUntil = time.Now().Add(time.Hour)
			check(low)
			state.CooldownUntil = time.Now().Add(-time.Second)
			check(high)
			state.QuotaBlocked = true
			check(low)
			state.QuotaBlocked = false
			_ = setModelAccountFilter(nil)
			check(free)
			catalogModels[freeSite][0].Multiplier = 0.5
			free.QuotaRemaining = 100.5
			check(high)
			check(high)
			observeModelCredit(httptest.NewRequest("POST", "/", nil), high, "other", map[string]any{"credit": 0.75}, 1)
			if high.QuotaRemaining != 101 {
				t.Fatal("quota snapshot changed")
			}
			check(free)
			applyQuotaObservation(high, 200, 99, 101, false, false, "", false, time.Now())
			check(high)
			free.QuotaRemaining = 101
			check(free)
			check(high)
			low.QuotaUnlimited = true
			check(low)
			low.QuotaUnlimited = false
			low.QuotaKnown = false
			low.QuotaRemaining = 500
			check(high)
		})
	}
}
