package lab

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"incident-lab/platform/internal/agentproto"
	"incident-lab/platform/internal/load"
	"incident-lab/platform/internal/ports"
	"incident-lab/platform/scenario"
)

// fakeBox — песочница в памяти: агент и сервис отвечают обычным HTTP.
type fakeBox struct {
	done     chan struct{}
	once     sync.Once
	requests atomic.Int64
	raised   atomic.Int64 // запросы поднятой нагрузки
	actions  atomic.Int64 // вызовы /action/*
	keysMu   sync.Mutex
	keys     []string
	srv      map[uint32]*http.Server
	ln       map[uint32]*memListener
}

type memListener struct {
	ch   chan net.Conn
	done chan struct{}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *memListener) Close() error   { return nil }
func (l *memListener) Addr() net.Addr { return &net.UnixAddr{} }

func newFakeBox() *fakeBox {
	b := &fakeBox{done: make(chan struct{}), srv: map[uint32]*http.Server{}, ln: map[uint32]*memListener{}}
	handlers := map[uint32]http.HandlerFunc{
		agentproto.PortControl: func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/action/") {
				b.actions.Add(1)
			}
			w.Write([]byte("ok"))
		},
		agentproto.PortService: func(w http.ResponseWriter, r *http.Request) {
			b.requests.Add(1)
			if r.URL.Path == "/raised" {
				b.raised.Add(1)
			}
			if k := r.Header.Get("Idempotency-Key"); k != "" {
				b.keysMu.Lock()
				b.keys = append(b.keys, k)
				b.keysMu.Unlock()
				w.Write([]byte(k))
			}
		},
	}
	for port, h := range handlers {
		l := &memListener{ch: make(chan net.Conn), done: b.done}
		s := &http.Server{Handler: h}
		b.srv[port], b.ln[port] = s, l
		go s.Serve(l)
	}
	return b
}

func (b *fakeBox) ID() string            { return "fake" }
func (b *fakeBox) Done() <-chan struct{} { return b.done }
func (b *fakeBox) Close() error {
	b.once.Do(func() { close(b.done) })
	return nil
}
func (b *fakeBox) Dial(ctx context.Context, port uint32) (net.Conn, error) {
	l, ok := b.ln[port]
	if !ok {
		return nil, errors.New("нет порта")
	}
	a, c := net.Pipe()
	select {
	case l.ch <- a:
		return c, nil
	case <-b.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type fakeProvider struct {
	mu    sync.Mutex
	boxes []*fakeBox
	tiers []string
}

func (p *fakeProvider) Create(_ context.Context, _, tier string) (ports.Sandbox, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := newFakeBox()
	p.boxes = append(p.boxes, b)
	p.tiers = append(p.tiers, tier)
	return b, nil
}

func testScenario(check scenario.Check) scenario.Scenario {
	return scenario.Scenario{ID: "s", Debrief: "разбор", Checks: []scenario.Check{check},
		Load: scenario.LoadProfile{RatePerSec: 100, Requests: []scenario.Request{{Weight: 1, Method: "GET", Path: "/"}}}}
}

func pass(context.Context, scenario.Env) scenario.Result { return scenario.Result{Pass: true} }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("не дождались: %s", what)
}

func state(l *Lab, s string) func() bool { return func() bool { return l.View().State == s } }

func newManager(p *fakeProvider, c scenario.Check, maxLabs int) *Manager {
	return NewManager(p, []scenario.Scenario{testScenario(c)}, Limits{MaxLabs: maxLabs, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
}

// Завершённый стенд не занимает место, пока его запись доживает до показа в браузере.
func TestEndedLabFreesSlot(t *testing.T) {
	m := newManager(&fakeProvider{}, scenario.Check{Name: "c", Run: pass}, 1)
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if _, err := m.Start("s", 1); !errors.Is(err, ErrLimit) {
		t.Fatalf("лимит не сработал: %v", err)
	}
	if err := m.Stop(l.View().ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ended", state(l, StateEnded))
	if _, err := m.Start("s", 1); err != nil {
		t.Fatalf("место не освободилось: %v", err)
	}
}

// Остановка стенда во время проверки не оставляет работающую нагрузку.
func TestStopDuringVerifyStopsLoad(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	check := scenario.Check{Name: "c", Run: func(context.Context, scenario.Env) scenario.Result {
		close(started)
		<-release
		return scenario.Result{}
	}}
	p := &fakeProvider{}
	m := newManager(p, check, 1)
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	<-started
	m.Stop(l.View().ID)
	waitFor(t, "ended", state(l, StateEnded))
	close(release)
	box := p.boxes[0]
	time.Sleep(50 * time.Millisecond)
	before := box.requests.Load()
	time.Sleep(200 * time.Millisecond)
	if after := box.requests.Load(); after != before {
		t.Fatalf("нагрузка идёт после остановки: %d → %d", before, after)
	}
	if got := l.View().State; got != StateEnded {
		t.Fatalf("состояние %s после конца проверки на мёртвом стенде", got)
	}
}

// Проверка, вызванная сразу после перехода в healthy, не роняет сервер.
func TestVerifyRightAfterBootDoesNotPanic(t *testing.T) {
	for range 200 {
		m := newManager(&fakeProvider{}, scenario.Check{Name: "c", Run: pass}, 1)
		l, err := m.Start("s", 1)
		if err != nil {
			t.Fatal(err)
		}
		for l.Verify() != nil {
		}
		m.Stop(l.View().ID)
		waitFor(t, "ended", state(l, StateEnded))
	}
}

// Лента не растёт без предела: текст событий частично задаёт пользователь.
func TestEventsAreBounded(t *testing.T) {
	l := &Lab{}
	for i := range maxEvents * 3 {
		l.event("edit", strconv.Itoa(i))
	}
	if len(l.events) != maxEvents {
		t.Fatalf("событий %d", len(l.events))
	}
	if last := l.events[len(l.events)-1].Text; last != strconv.Itoa(maxEvents*3-1) {
		t.Fatalf("последнее событие %q", last)
	}
}

func TestVerifyResolvesAndShowsDebrief(t *testing.T) {
	m := newManager(&fakeProvider{}, scenario.Check{Name: "c", Run: pass}, 1)
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Verify(); !errors.Is(err, ErrBusy) {
		t.Fatalf("проверка на загружающемся стенде: %v", err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if l.View().Debrief != "" {
		t.Fatal("разбор виден до решения")
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resolved", state(l, StateResolved))
	if l.View().Debrief == "" {
		t.Fatal("нет разбора")
	}
}

func raisedScenario(after time.Duration) scenario.Scenario {
	sc := testScenario(scenario.Check{Name: "c", Run: pass})
	sc.Rise = &scenario.Rise{After: after, Load: scenario.LoadProfile{RatePerSec: 100,
		Requests: []scenario.Request{{Weight: 1, Method: "GET", Path: "/raised"}}}}
	return sc
}

func startRaised(t *testing.T, after time.Duration) (*Lab, *fakeBox) {
	t.Helper()
	p := &fakeProvider{}
	m := NewManager(p, []scenario.Scenario{raisedScenario(after)}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Stop(l.View().ID) })
	waitFor(t, "healthy", state(l, StateHealthy))
	return l, p.boxes[0]
}

func TestRiseReplacesLoad(t *testing.T) {
	_, b := startRaised(t, 50*time.Millisecond)
	waitFor(t, "поднятая нагрузка", func() bool { return b.raised.Load() > 0 })
}

// После проверки нагрузка не затихает заново: иначе провал выглядел бы как улучшение.
func TestVerifyResumesRaisedLoad(t *testing.T) {
	l, b := startRaised(t, time.Hour)
	waitFor(t, "тихая нагрузка", func() bool { return b.requests.Load() > 0 })
	if b.raised.Load() != 0 {
		t.Fatal("нагрузка поднялась раньше срока")
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "поднятая нагрузка", func() bool { return b.raised.Load() > 0 })
}

// Кончившийся бюджет проверки — ошибка: укороченный прогон выглядел бы успехом.
func TestRunLoadReportsExpiredBudget(t *testing.T) {
	l, _ := startRaised(t, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	e := &env{l: l, seed: 1}
	p := scenario.LoadProfile{RatePerSec: 10, Requests: []scenario.Request{{Weight: 1, Method: "GET", Path: "/"}}}
	if _, err := e.RunLoad(ctx, p, time.Hour); err == nil {
		t.Fatal("нет ошибки")
	}
}

// Список задач идёт на главную с описанием и в постоянном порядке.
func TestScenariosListed(t *testing.T) {
	m := NewManager(nil, []scenario.Scenario{
		{ID: "b", Title: "Второй", Summary: "что случилось", Stack: "Go"},
		{ID: "a", Title: "Первый"},
	}, Limits{})
	got := m.Scenarios()
	if len(got) != 2 || got[0].ID != "a" || got[1] != (ScenarioInfo{ID: "b", Title: "Второй", Summary: "что случилось", Stack: "Go"}) {
		t.Fatalf("%+v", got)
	}
}

// Подсказки открываются строго по порядку: следующие не видны, повтор не открывает лишнюю.
func TestHintsOpenInOrder(t *testing.T) {
	var runs atomic.Int32
	sc := testScenario(scenario.Check{Name: "c", Run: func(context.Context, scenario.Env) scenario.Result {
		return scenario.Result{Pass: runs.Add(1) > 1}
	}})
	sc.Hints = []scenario.Hint{{Title: "1", Text: "первая"}, {Title: "2", Text: "вторая"}}
	m := NewManager(&fakeProvider{}, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.OpenHint(1); !errors.Is(err, ErrBusy) {
		t.Fatalf("подсказка на загружающемся стенде: %v", err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if err := l.OpenHint(1); !errors.Is(err, ErrBusy) {
		t.Fatalf("подсказка до сбоя: %v", err)
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "неудачная проверка", func() bool { return l.View().Report != nil })
	opened := func() int { return len(l.View().Hints) }
	if v := l.View(); opened() != 0 || v.HintsAll != 2 {
		t.Fatalf("до открытия: %+v", v.Hints)
	}
	for _, c := range []struct{ n, want int }{{2, 0}, {0, 0}, {1, 1}, {1, 1}, {3, 1}, {2, 2}, {3, 2}} {
		if err := l.OpenHint(c.n); err != nil {
			t.Fatal(err)
		}
		if opened() != c.want {
			t.Fatalf("OpenHint(%d): открыто %d, ждали %d", c.n, opened(), c.want)
		}
	}
	if got := l.View().Hints[1]; got != (Hint{Title: "2", Text: "вторая"}) {
		t.Fatalf("%+v", got)
	}
	n := 0
	for _, e := range l.View().Events {
		if e.Kind == "hint" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("в журнале %d записей о подсказках", n)
	}
	// После закрытия инцидента счётчик в разборе не меняется.
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resolved", state(l, StateResolved))
	if err := l.OpenHint(3); !errors.Is(err, ErrBusy) {
		t.Fatalf("подсказка после закрытия: %v", err)
	}
}

// Последняя подсказка открывает разбор до успеха, и это видно в снимке и журнале.
func TestLastHintOpensDebrief(t *testing.T) {
	var runs atomic.Int32
	sc := testScenario(scenario.Check{Name: "c", Run: func(context.Context, scenario.Env) scenario.Result {
		return scenario.Result{Pass: runs.Add(1) > 1}
	}})
	sc.Hints = []scenario.Hint{{Title: "1", Text: "первая"}, {Title: "2", Text: "вторая"}}
	m := NewManager(&fakeProvider{}, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "неудачная проверка", func() bool { return l.View().Report != nil && l.View().State == StateHealthy })
	if err := l.OpenHint(1); err != nil {
		t.Fatal(err)
	}
	if v := l.View(); v.Debrief != "" || v.Early {
		t.Fatalf("разбор открыт не последней подсказкой: %+v", v)
	}
	if err := l.OpenHint(2); err != nil {
		t.Fatal(err)
	}
	v := l.View()
	if v.Debrief == "" || !v.Early || v.Solved != nil {
		t.Fatalf("после последней подсказки: debrief=%q early=%v solved=%v", v.Debrief, v.Early, v.Solved)
	}
	n := 0
	for _, e := range v.Events {
		if e.Kind == "debrief" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("в журнале %d записей об открытии разбора", n)
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resolved", state(l, StateResolved))
	if v := l.View(); !v.Early || v.Solved == nil {
		t.Fatalf("после успеха отметка пропала: early=%v solved=%v", v.Early, v.Solved)
	}
}

// Заработанный разбор не закрывается проваленной повторной проверкой, время успеха не сдвигается.
func TestDebriefStaysAfterFailedRecheck(t *testing.T) {
	var runs atomic.Int32
	m := newManager(&fakeProvider{}, scenario.Check{Name: "c", Run: func(context.Context, scenario.Env) scenario.Result {
		return scenario.Result{Pass: runs.Add(1) == 1}
	}}, 1)
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resolved", state(l, StateResolved))
	first := l.View()
	if first.Solved == nil || first.Early {
		t.Fatalf("после успеха: solved=%v early=%v", first.Solved, first.Early)
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "повтор провален", state(l, StateAlert))
	v := l.View()
	if v.Debrief == "" {
		t.Fatal("разбор закрылся после проваленного повтора")
	}
	if !v.Solved.Equal(*first.Solved) {
		t.Fatalf("время успеха сдвинулось: %v → %v", first.Solved, v.Solved)
	}
}

func TestAlertReason(t *testing.T) {
	second := func(sent, failed, p95 int) load.Sample { return load.Sample{Sent: sent, Failed: failed, P95Ms: p95} }
	met := func(sent int, v float64) load.Sample { return load.Sample{Sent: sent, Metric: &v} }
	both := scenario.Alert{MinErrorRate: 0.2, MaxP95: 500 * time.Millisecond}
	secMetric := &scenario.Metric{Action: "mail-lag", Kind: scenario.MetricSeconds, Title: "Письмо ждёт", Hint: "Возраст", Alert: "самая старая задача ждёт"}
	cntMetric := &scenario.Metric{Action: "psp-dups", Kind: scenario.MetricCount, Title: "Дубли", Hint: "За 30 с", Unit: "шт", Alert: "повторных списаний за 30 с:"}
	noUnitMetric := &scenario.Metric{Action: "dups", Kind: scenario.MetricCount, Title: "Дубли", Hint: "За 30 с", Alert: "повторных списаний:"}
	lagged := scenario.Alert{MinErrorRate: 0.2, MaxMetric: 30}
	counted := scenario.Alert{MaxMetric: 5}
	for _, c := range []struct {
		name    string
		alert   scenario.Alert
		metric  *scenario.Metric
		samples []load.Sample
		want    string // часть записи, пусто — алерта нет
	}{
		{"тишина", both, nil, []load.Sample{second(10, 0, 3), second(10, 0, 3)}, ""},
		{"нет запросов", both, nil, nil, ""},
		{"ошибки", both, nil, []load.Sample{second(10, 2, 3)}, "2 из 10"},
		{"ошибки ниже порога", both, nil, []load.Sample{second(10, 1, 3)}, ""},
		{"медленно", both, nil, []load.Sample{second(10, 0, 900), second(10, 0, 800), second(10, 0, 3)}, "800 мс"},
		{"одна медленная секунда", both, nil, []load.Sample{second(10, 0, 900), second(10, 0, 3), second(10, 0, 3)}, ""},
		{"порог ошибок выключен", scenario.Alert{MaxP95: time.Second}, nil, []load.Sample{second(10, 10, 3)}, ""},
		{"порог времени выключен", scenario.Alert{MinErrorRate: 0.2}, nil, []load.Sample{second(10, 0, 9000)}, ""},
		{"отставание", lagged, secMetric, []load.Sample{met(10, 40), second(10, 0, 3), met(10, 45), met(10, 1)}, "самая старая задача ждёт 40 с"},
		{"отставание без запросов", lagged, secMetric, []load.Sample{met(0, 40), met(0, 50), met(0, 45)}, "самая старая задача ждёт 45 с"},
		{"округление метрики", lagged, secMetric, []load.Sample{met(10, 30.6), met(10, 31.2), met(10, 1)}, "самая старая задача ждёт 31 с"},
		{"ровно порог счётчика", counted, cntMetric, []load.Sample{met(10, 5), met(10, 5), met(10, 6)}, "повторных списаний за 30 с: 5 шт"},
		{"счётчик без единицы", counted, noUnitMetric, []load.Sample{met(10, 7), met(10, 8), met(10, 7)}, "АЛЕРТ: повторных списаний: 7"},
		{"метрика nil при MaxMetric > 0", counted, nil, []load.Sample{met(10, 9), met(10, 9), met(10, 9)}, ""},
		{"мало замеров метрики", lagged, secMetric, []load.Sample{met(10, 90), met(10, 90)}, ""},
		{"чётное число замеров, выброс сверху", lagged, secMetric, []load.Sample{met(10, 1), met(10, 2), met(10, 40), met(10, 90)}, ""},
		{"один большой выброс", lagged, secMetric, []load.Sample{met(10, 90), met(10, 1), met(10, 2)}, ""},
		{"метрика без замеров", lagged, secMetric, []load.Sample{second(10, 0, 3)}, ""},
		{"порог метрики выключен", both, secMetric, []load.Sample{met(10, 90), met(10, 90), met(10, 90)}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := alertReason(c.alert, c.metric, c.samples)
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("%q, ждали %q", got, c.want)
			}
			if strings.HasSuffix(got, " ") {
				t.Fatalf("висячий пробел в алерте: %q", got)
			}
		})
	}
}

func TestParseMetric(t *testing.T) {
	for in, want := range map[string]float64{"12": 12, " 0.5\n": 0.5, "0": 0, "86400": 86400} {
		if got, ok := parseMetric(in, scenario.MetricSeconds); !ok || got != want {
			t.Errorf("seconds %q: %v %v", in, got, ok)
		}
	}
	for in, want := range map[string]float64{"0": 0, "15": 15, "99999": 99999} {
		if got, ok := parseMetric(in, scenario.MetricCount); !ok || got != want {
			t.Errorf("count %q: %v %v", in, got, ok)
		}
	}
	// Вывод из песочницы: всё, кроме одного разумного числа в пределах каркаса, отбрасывается.
	for _, in := range []string{"", "abc", "-1", "NaN", "Inf", "-Inf", "1e9", "86401", "12 13", "12s"} {
		if _, ok := parseMetric(in, scenario.MetricSeconds); ok {
			t.Errorf("seconds %q принят", in)
		}
	}
	if _, ok := parseMetric("100000", scenario.MetricCount); ok {
		t.Error("count 100000 сверх потолка 99999 принят")
	}
	if _, ok := parseMetric("5", scenario.MetricKind("unknown")); ok {
		t.Error("неизвестный MetricKind принят")
	}
}

// Опрос пишет замеры, пропускает мусор и ошибки и завершается с контекстом: иначе
// stopLoad перед проверкой починки ждал бы его вечно.
func TestPollMetric(t *testing.T) {
	var n atomic.Int32
	action := func(ctx context.Context, name string) (string, error) {
		if name != "queue-lag" {
			t.Errorf("действие %q", name)
		}
		switch n.Add(1) % 3 {
		case 0:
			return "", errors.New("нет ответа")
		case 1:
			return "мусор", nil
		}
		return "7", nil
	}
	rec := &load.Recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m := &scenario.Metric{Action: "queue-lag", Kind: scenario.MetricCount}
	go func() { pollMetric(ctx, 5*time.Millisecond, m, action, rec); close(done) }()
	for n.Load() < 9 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("опрос не остановился")
	}
	got := 0
	for _, s := range rec.Since(0, time.Now().Add(time.Second)) {
		if s.Metric != nil {
			got++
			if *s.Metric != 7 {
				t.Fatalf("%v", *s.Metric)
			}
		}
	}
	if got == 0 {
		t.Fatal("нет замеров")
	}
}

// env.Do передаёт пользовательские заголовки и отклоняет невалидные до обращения к сервису,
// а Lab.runs выдаёт уникальный {seq} каждому RunLoad и фазе нагрузки на стенде.
func TestEnvDoHeadersAndUniqueSeq(t *testing.T) {
	p := &fakeProvider{}
	seqProfile := scenario.LoadProfile{
		RatePerSec: 40,
		Requests: []scenario.Request{{
			Weight:  1,
			Method:  http.MethodPost,
			Path:    "/payments",
			Body:    `{"seq":{seq}}`,
			Headers: map[string]string{"Idempotency-Key": "pay-{seq}"},
		}},
	}
	sc := testScenario(scenario.Check{Name: "hdr-seq", Run: func(ctx context.Context, e scenario.Env) scenario.Result {
		if _, _, err := e.Do(ctx, http.MethodPost, "/payments", "{}", scenario.Header{Name: "Host", Value: "evil"}); err == nil || errors.Is(err, errNoAnswer) {
			return scenario.Result{Detail: fmt.Sprintf("заголовок Host не отклонён до RoundTrip: %v", err)}
		}
		st, body, err := e.Do(ctx, http.MethodPost, "/payments", "{}", scenario.Header{Name: "Idempotency-Key", Value: "k-123"})
		if err != nil || st != http.StatusOK || string(body) != "k-123" {
			return scenario.Result{Detail: fmt.Sprintf("st=%d body=%q err=%v", st, string(body), err)}
		}
		if _, err := e.RunLoad(ctx, seqProfile, 80*time.Millisecond); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if _, err := e.RunLoad(ctx, seqProfile, 80*time.Millisecond); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		return scenario.Result{Pass: true}
	}})
	sc.Load = seqProfile
	sc.Rise = &scenario.Rise{After: 50 * time.Millisecond, Load: seqProfile}
	m := NewManager(p, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	time.Sleep(120 * time.Millisecond)
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resolved", state(l, StateResolved))
	time.Sleep(80 * time.Millisecond)
	m.Stop(l.View().ID)
	waitFor(t, "ended", state(l, StateEnded))

	p.mu.Lock()
	box := p.boxes[0]
	p.mu.Unlock()
	box.keysMu.Lock()
	keys := append([]string(nil), box.keys...)
	box.keysMu.Unlock()
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("повторяющийся ключ %q между фазами/прогонами (всего ключей %d)", k, len(keys))
		}
		seen[k] = true
	}
	if !seen["k-123"] || len(seen) < 6 {
		t.Fatalf("мало уникальных ключей (%d), k-123=%v", len(seen), seen["k-123"])
	}
}

// Lab.boot передаёт тир ресурсов сценария провайдеру песочниц (ADR 0014).
func TestStartPassesScenarioTier(t *testing.T) {
	p := &fakeProvider{}
	sc := testScenario(scenario.Check{Name: "c", Run: pass})
	sc.Tier = scenario.TierSmall
	m := NewManager(p, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	p.mu.Lock()
	tiers := append([]string(nil), p.tiers...)
	p.mu.Unlock()
	if len(tiers) != 1 || tiers[0] != string(scenario.TierSmall) {
		t.Fatalf("провайдер получил тиры %v, ждали [%q]", tiers, scenario.TierSmall)
	}
	m.Stop(l.View().ID)
	waitFor(t, "ended", state(l, StateEnded))
}

// Паника в горутине нагрузки (например, пустой профиль) не роняет процесс и не вешает Stop.
func TestStartLoadPanicDoesNotHangStop(t *testing.T) {
	p := &fakeProvider{}
	sc := testScenario(scenario.Check{Name: "c", Run: pass})
	sc.Load = scenario.LoadProfile{RatePerSec: 100}
	m := NewManager(p, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", state(l, StateHealthy))
	time.Sleep(30 * time.Millisecond) // даём тикеру нагрузки сработать и поймать панику
	m.Stop(l.View().ID)
	waitFor(t, "ended", state(l, StateEnded))
}

// runFault срабатывает после After, уважает Every и minFaultEvery, переживает ошибки
// действия и мгновенно завершается при отмене контекста (ADR 0015).
func TestRunFault(t *testing.T) {
	oldMin := minFaultEvery
	minFaultEvery = 15 * time.Millisecond
	t.Cleanup(func() { minFaultEvery = oldMin })

	// Разовый сбой (Every == 0).
	var onceCalls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runFault(ctx, scenario.Fault{After: 10 * time.Millisecond, Action: "dep-blip"}, true, func(_ context.Context, name string) (string, error) {
			if name != "dep-blip" {
				t.Errorf("действие %q", name)
			}
			onceCalls.Add(1)
			return "", nil
		}, "l1", "s1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("разовый runFault не завершился")
	}
	cancel()
	if got := onceCalls.Load(); got != 1 {
		t.Fatalf("разовый сбой вызвался %d раз, ждали 1", got)
	}

	// Повторный сбой с Every < minFaultEvery прижимается к minFaultEvery и останавливается по ctx.
	var repCalls atomic.Int32
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	start := time.Now()
	go func() {
		runFault(ctx2, scenario.Fault{After: time.Hour, Every: time.Millisecond, Action: "dep-blip"}, false, func(_ context.Context, _ string) (string, error) {
			if repCalls.Add(1) == 1 {
				return "", errors.New("временная ошибка")
			}
			return "ok", nil
		}, "l1", "s1")
		close(done2)
	}()
	waitFor(t, "три вызова Fault", func() bool { return repCalls.Load() >= 3 })
	elapsed := time.Since(start)
	cancel2()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("повторный runFault не остановился")
	}
	if elapsed < 25*time.Millisecond {
		t.Fatalf("minFaultEvery не сработал: 3 вызова за %v", elapsed)
	}
}

// После Verify сбой по расписанию запускается сразу (quiet=false), не дожидаясь After.
func TestVerifyTriggersFaultImmediately(t *testing.T) {
	p := &fakeProvider{}
	sc := testScenario(scenario.Check{Name: "c", Run: pass})
	sc.Fault = &scenario.Fault{After: time.Hour, Action: "dep-blip"}
	m := NewManager(p, []scenario.Scenario{sc}, Limits{MaxLabs: 1, MaxLifetime: time.Minute, IdleTimeout: time.Minute})
	l, err := m.Start("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Stop(l.View().ID) })
	waitFor(t, "healthy", state(l, StateHealthy))
	b := p.boxes[0]
	if b.actions.Load() != 0 {
		t.Fatal("сбой сработал раньше After")
	}
	if err := l.Verify(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "вызов Fault после Verify", func() bool { return b.actions.Load() > 0 })
}
