package sloworders

import (
	"context"
	"testing"
	"time"

	"incident-lab/platform/scenario"
)

func TestExpectedLists(t *testing.T) {
	got := wantRegular(15000)
	if len(got) != 20 || got[0] != 3994999 || got[1] != 3974999 || got[0]%20000+1 != 15000 {
		t.Fatalf("список: %v", got)
	}
	if r := wantRare(rareFirst); r[0] != 3 || r[2] != 1 {
		t.Fatalf("редкий: %v", r)
	}
	if r := wantRare(rareLast); r[0] != 600 {
		t.Fatalf("редкий: %v", r)
	}
}

type fakeEnv struct {
	stats  scenario.Stats
	status int
	body   string
}

func (e fakeEnv) Do(context.Context, string, string, string, ...scenario.Header) (int, []byte, error) {
	return e.status, []byte(e.body), nil
}

func (e fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return e.stats, nil
}

func (e fakeEnv) Action(context.Context, string) (string, error) { return "", nil }

// Быстрый пустой ответ нагрузке не виден: успех решает сверка.
func TestSurgeRejectsWrongLists(t *testing.T) {
	fast := scenario.Stats{Sent: 100, OK: 100, P95: time.Millisecond}
	res := checkSurge(context.Background(), fakeEnv{stats: fast, status: 200, body: `{"orders":[]}`})
	if res.Pass || res.Hint != hintLists {
		t.Fatalf("%+v", res)
	}
}

// Отказ под нагрузкой не считается неверным списком, иначе подсказка уводит от причины.
func TestSurgeOverloadIsNotWrongList(t *testing.T) {
	slow := scenario.Stats{Sent: 100, Failed: 40, P95: time.Second}
	res := checkSurge(context.Background(), fakeEnv{stats: slow, status: 503})
	if res.Pass || res.Hint != hintSlow {
		t.Fatalf("%+v", res)
	}
}

// Заглушка мимо сверки не знает заранее, кого спросят: обход покрывает диапазоны.
func TestProbesCoverRanges(t *testing.T) {
	seen := map[int]bool{}
	for i := range 250 {
		c, want := probeAt(i)
		if c >= buyerFirst && c <= buyerLast {
			t.Fatalf("покупатель %d меняется нагрузкой", c)
		}
		if len(want) == 0 {
			t.Fatalf("покупатель %d: пустой список", c)
		}
		seen[c] = true
	}
	if len(seen) < 200 {
		t.Fatalf("обошли %d покупателей", len(seen))
	}
}

// «С запасом» в проверке — не меньше четверти сверх пика по самому тяжёлому запросу.
func TestSurgeExceedsPeak(t *testing.T) {
	lists := func(p scenario.LoadProfile) float64 {
		var all, l int
		for _, r := range p.Requests {
			all += r.Weight
			if r.Path == "/customers/{id}/orders" {
				l += r.Weight
			}
		}
		return float64(p.RatePerSec) * float64(l) / float64(all)
	}
	peak, surge := lists(New().Rise.Load), lists(surgeLoad())
	if surge < 1.25*peak {
		t.Fatalf("списков в проверке %.1f/с, в пике %.1f/с: запас меньше 1,25", surge, peak)
	}
}

// Заказ в обход сервиса (через insert-order) должен сразу появляться в списке:
// так ловится кеш с прогревом или копия таблицы, знающая только о POST /orders.
func TestNewOrderCatchesDirectInsertMiss(t *testing.T) {
	var calls int
	env := funcEnv{
		do: func(method, path string) (int, string) {
			calls++
			switch {
			case method == "GET" && path == "/customers/15100/orders":
				if calls == 1 {
					return 200, `{"orders":[{"id":100}]}`
				}
				return 200, `{"orders":[{"id":500},{"id":100}]}`
			case method == "POST" && path == "/orders":
				return 201, `{"order_id":500}`
			case method == "GET" && path == "/customers/15101/orders":
				// Кеш/витрина не увидел заказ 501, записанный напрямую в базу.
				return 200, `{"orders":[{"id":200}]}`
			}
			return 500, ""
		},
		action: func(name string) (string, error) {
			if name != "insert-order" {
				t.Errorf("неожиданное действие %q", name)
			}
			return "501\n", nil
		},
	}
	res := checkNewOrder(context.Background(), env)
	if res.Pass || res.Hint != hintStale {
		t.Fatalf("ждали провал с hintStale, получили %+v", res)
	}
}

type funcEnv struct {
	do     func(method, path string) (int, string)
	action func(name string) (string, error)
}

func (e funcEnv) Do(_ context.Context, method, path, _ string, _ ...scenario.Header) (int, []byte, error) {
	st, body := e.do(method, path)
	return st, []byte(body), nil
}

func (e funcEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return scenario.Stats{}, nil
}

func (e funcEnv) Action(_ context.Context, name string) (string, error) { return e.action(name) }
