package poolexhausted

import (
	"context"
	"testing"
	"time"

	"incident-lab/platform/scenario"
)

type fakeEnv struct {
	stats      scenario.Stats
	leaked     string
	losses     []string
	lossCalled int
}

func (e *fakeEnv) Do(context.Context, string, string, string, ...scenario.Header) (int, []byte, error) {
	return 0, nil, nil
}

func (e *fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return e.stats, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	switch name {
	case "leaked-tx":
		if e.leaked == "" {
			return "0", nil
		}
		return e.leaked, nil
	case "session-losses":
		if len(e.losses) == 0 {
			return "0", nil
		}
		i := min(e.lossCalled, len(e.losses)-1)
		e.lossCalled++
		return e.losses[i], nil
	}
	return "0", nil
}

// Подсказки на проверке под нагрузкой привязаны к признакам в базе: обрывы сессий и зависшие транзакции.
func TestSurgeHintsFollowSymptoms(t *testing.T) {
	ok := scenario.Stats{Sent: 1000, Failed: 0, P95: 5 * time.Millisecond}
	slow := scenario.Stats{Sent: 1000, Failed: 0, P95: maxP95 + time.Millisecond}
	over := scenario.Stats{Sent: 1000, Failed: 6, P95: time.Millisecond}
	for _, c := range []struct {
		name string
		env  *fakeEnv
		pass bool
		hint string
	}{
		{"чисто", &fakeEnv{stats: ok, leaked: "0"}, true, ""},
		{"ошибки с утечкой сверх штатного пула", &fakeEnv{stats: over, leaked: "25"}, false, hintBigPool},
		{"ошибки с утечкой в пределах штатного пула", &fakeEnv{stats: over, leaked: "14"}, false, ""},
		{"ошибки без утечки", &fakeEnv{stats: over, leaked: "0"}, false, ""},
		{"p95 с утечкой", &fakeEnv{stats: slow, leaked: "3"}, false, hintRestart},
		{"p95 без утечки", &fakeEnv{stats: slow, leaked: "0"}, false, ""},
		{"тихая утечка сверх штатного пула", &fakeEnv{stats: ok, leaked: "25"}, false, hintBigPool},
		{"тихая утечка в пределах штатного пула", &fakeEnv{stats: ok, leaked: "14"}, false, ""},
		{"обрывы сессий без ошибок", &fakeEnv{stats: ok, losses: []string{"0", "5"}}, false, hintTimeout},
		{"обрывы сессий и шум по ошибкам", &fakeEnv{stats: over, losses: []string{"0", "5"}}, false, hintTimeout},
		{"обрывы сессий и высокий p95", &fakeEnv{stats: slow, losses: []string{"0", "5"}}, false, hintTimeout},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := checkSurge(context.Background(), c.env)
			if res.Pass != c.pass || res.Hint != c.hint {
				t.Fatalf("%+v", res)
			}
		})
	}
}
