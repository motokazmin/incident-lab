package lab_test

import (
	"testing"

	"incident-lab/platform/internal/sandbox/firecracker"
	"incident-lab/scenarios"
)

// Держит связь контракта сценариев и провайдера без KVM: каждый сюжет из scenarios.All()
// должен ссылаться на тир, который существует в firecracker.Defaults.
func TestAllScenariosHaveProviderTier(t *testing.T) {
	tiers := firecracker.Defaults("", "").Tiers
	for _, sc := range scenarios.All() {
		tier := string(sc.Tier)
		if tier == "" {
			tier = "standard"
		}
		if _, ok := tiers[tier]; !ok {
			t.Errorf("сюжет %s: тир %q не задан в firecracker.Defaults", sc.ID, tier)
		}
	}
}
