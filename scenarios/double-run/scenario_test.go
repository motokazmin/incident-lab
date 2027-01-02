package doublerun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"incident-lab/platform/scenario"
)

type fakeEnv struct {
	mu           sync.Mutex
	nextOrderID  int64
	mode         string
	replicas     int
	primaryStop  bool
	replica2Dead bool
	inFlight     int64

	dupFactor    int // 1 = чисто, 2 = дубли
	noPayouts    bool
	tableLocked  bool
	poolLeaked   bool
	noFailover   bool
	stuckOnCrash bool

	transfers   int
	totalCents  int64
	bySeller    map[int]int64
	orderCounts map[int64]int
	payoutTotal map[int]int64
	pendingCrashOrder int64
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		mode:        "normal",
		replicas:    2,
		dupFactor:   1,
		bySeller:    map[int]int64{},
		orderCounts: map[int64]int{},
		payoutTotal: map[int]int64{},
	}
}

func (e *fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return scenario.Stats{}, nil
}

func (e *fakeEnv) settleOrderLocked(oid int64, seller int, amount int64) {
	if e.noPayouts {
		return
	}
	times := e.dupFactor
	if times < 1 {
		times = 1
	}
	for range times {
		e.transfers++
		e.totalCents += amount
		e.bySeller[seller] += amount
		e.orderCounts[oid]++
		e.payoutTotal[seller] += amount
	}
}

func (e *fakeEnv) Do(_ context.Context, method, path, body string, _ ...scenario.Header) (int, []byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if method == http.MethodPost && path == "/orders" {
		if e.mode == "slow" && e.inFlight > 0 && e.tableLocked {
			return http.StatusServiceUnavailable, nil, fmt.Errorf("context deadline exceeded")
		}
		var req struct {
			SellerID    int   `json:"seller_id"`
			AmountCents int64 `json:"amount_cents"`
		}
		_ = json.Unmarshal([]byte(body), &req)
		e.nextOrderID++
		oid := e.nextOrderID

		if e.mode == "slow" && req.SellerID == 210 {
			e.inFlight = 1
		}
		e.settleOrderLocked(oid, req.SellerID, req.AmountCents)
		b, _ := json.Marshal(createdOrder{ID: oid, SellerID: req.SellerID, AmountCents: req.AmountCents})
		return http.StatusCreated, b, nil
	}
	if method == http.MethodGet && strings.HasPrefix(path, "/sellers/") {
		b, _ := json.Marshal(map[string]any{"seller_id": 101, "total_cents": e.payoutTotal[101]})
		return http.StatusOK, b, nil
	}
	if method == http.MethodGet && path == "/runs" {
		return http.StatusOK, []byte("[]"), nil
	}
	return http.StatusNotFound, nil, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "bank-mode-normal":
		e.mode = "normal"
		e.inFlight = 0
		return "ok", nil
	case "bank-mode-pool":
		e.mode = "pool"
		e.inFlight = 0
		return "ok", nil
	case "bank-mode-slow":
		e.mode = "slow"
		return "ok", nil
	case "bank-mode-abortable":
		e.mode = "abortable"
		return "ok", nil
	case "replicas-1":
		e.replicas = 1
		e.primaryStop = false
		return "ok", nil
	case "replicas-2", "scale-up":
		e.replicas = 2
		e.primaryStop = false
		e.replica2Dead = false
		return "ok", nil
	case "replicas-3":
		e.replicas = 3
		e.primaryStop = false
		e.replica2Dead = false
		return "ok", nil
	case "primary-stop":
		e.primaryStop = true
		return "ok", nil
	case "primary-cont":
		e.primaryStop = false
		if e.pendingCrashOrder > 0 {
			oid := e.pendingCrashOrder
			e.pendingCrashOrder = 0
			if !e.stuckOnCrash {
				e.settleOrderLocked(oid, 501, 5000)
			}
		}
		return "ok", nil
	case "kill-replica2":
		e.replica2Dead = true
		e.inFlight = 0
		return "ok", nil
	case "drain-orders":
		return "ok", nil
	case "bank-reset":
		e.transfers = 0
		e.totalCents = 0
		e.bySeller = map[int]int64{}
		e.orderCounts = map[int64]int{}
		e.inFlight = 0
		return "ok", nil
	case "order-via-replica2":
		ids := make([]int64, 0, 4)
		pairs := [][2]int{{401, 1100}, {402, 1200}, {403, 1300}, {404, 1400}}
		for _, p := range pairs {
			e.nextOrderID++
			oid := e.nextOrderID
			ids = append(ids, oid)
			if !e.poolLeaked && !e.noFailover {
				e.settleOrderLocked(oid, p[0], int64(p[1]))
			}
		}
		b, _ := json.Marshal(ids)
		return string(b), nil
	case "order-crash-via-replica2":
		e.nextOrderID++
		oid := e.nextOrderID
		e.pendingCrashOrder = oid
		e.inFlight = 1
		return fmt.Sprintf("%d\n", oid), nil
	case "pg-advisory-held":
		if e.poolLeaked {
			return "1\n", nil
		}
		return "0\n", nil
	case "bank-stats":
		if e.mode == "slow" && e.inFlight > 0 && e.totalCents >= 11500 {
			e.inFlight = 0
		}
		dupOrders := 0
		for _, c := range e.orderCounts {
			if c > 1 {
				dupOrders += c - 1
			}
		}
		b, _ := json.Marshal(bankStats{
			InFlight:    e.inFlight,
			Transfers:   e.transfers,
			TotalCents:  e.totalCents,
			BySeller:    e.bySeller,
			OrderCounts: e.orderCounts,
			DupOrders:   dupOrders,
			Mode:        e.mode,
		})
		return string(b), nil
	default:
		return "", fmt.Errorf("unknown action %q", name)
	}
}

func fastTimers(t *testing.T) {
	t.Helper()
	orig := struct {
		poll, idle, drain, base, quiet, slowStart, slowFin, poolR, postR, fail, crashIn, crashRec, postKill time.Duration
	}{
		pollEvery, idleTimeout, drainSettlePause, baselineTimeout, quietExtra,
		slowStartTimeout, slowFinishTimeout, poolRoundTimeout, postRoundPause,
		failoverTimeout, crashInFlightWait, crashRecoverTimeout, postKillPause,
	}
	pollEvery = 2 * time.Millisecond
	idleTimeout = 50 * time.Millisecond
	drainSettlePause = 2 * time.Millisecond
	baselineTimeout = 50 * time.Millisecond
	quietExtra = 2 * time.Millisecond
	slowStartTimeout = 50 * time.Millisecond
	slowFinishTimeout = 50 * time.Millisecond
	poolRoundTimeout = 50 * time.Millisecond
	postRoundPause = 2 * time.Millisecond
	failoverTimeout = 50 * time.Millisecond
	crashInFlightWait = 50 * time.Millisecond
	crashRecoverTimeout = 50 * time.Millisecond
	postKillPause = 2 * time.Millisecond
	t.Cleanup(func() {
		pollEvery = orig.poll
		idleTimeout = orig.idle
		drainSettlePause = orig.drain
		baselineTimeout = orig.base
		quietExtra = orig.quiet
		slowStartTimeout = orig.slowStart
		slowFinishTimeout = orig.slowFin
		poolRoundTimeout = orig.poolR
		postRoundPause = orig.postR
		failoverTimeout = orig.fail
		crashInFlightWait = orig.crashIn
		crashRecoverTimeout = orig.crashRec
		postKillPause = orig.postKill
	})
}

func TestChecksPassOnCleanEnv(t *testing.T) {
	fastTimers(t)
	env := newCleanEnv()
	for _, ch := range New().Checks {
		res := ch.Run(context.Background(), env)
		if !res.Pass {
			t.Fatalf("проверка %q провалилась на чистом стенде: %s (hint: %s)", ch.Name, res.Detail, res.Hint)
		}
	}
}

func TestChecksFailBranches(t *testing.T) {
	fastTimers(t)

	t.Run("duplicates", func(t *testing.T) {
		env := newCleanEnv()
		env.dupFactor = 2
		res := checkTwoReplicas(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "дважды") {
			t.Fatalf("ждали провал с подсказкой о дублях, получили: %+v", res)
		}
	})

	t.Run("no-payouts", func(t *testing.T) {
		env := newCleanEnv()
		env.noPayouts = true
		res := checkTwoReplicas(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "не доходят") {
			t.Fatalf("ждали провал без выплат, получили: %+v", res)
		}
	})

	t.Run("table-lock", func(t *testing.T) {
		env := newCleanEnv()
		env.tableLocked = true
		res := checkSlowThreeReplicas(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "блокирует") {
			t.Fatalf("ждали провал по LOCK TABLE, получили: %+v", res)
		}
	})

	t.Run("pool-leak", func(t *testing.T) {
		env := newCleanEnv()
		env.poolLeaked = true
		res := checkPoolAndFailover(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "пуле") {
			t.Fatalf("ждали провал по утечке в пуле, получили: %+v", res)
		}
	})

	t.Run("no-failover", func(t *testing.T) {
		env := newCleanEnv()
		env.noFailover = true
		res := checkPoolAndFailover(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "перехватывает") {
			t.Fatalf("ждали провал failover, получили: %+v", res)
		}
	})

	t.Run("stuck-after-crash", func(t *testing.T) {
		env := newCleanEnv()
		env.stuckOnCrash = true
		res := checkLeaderCrash(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "аварийного") {
			t.Fatalf("ждали провал после SIGKILL, получили: %+v", res)
		}
	})
}

// TestRepairsCompile проверяет, что каждая правка Go-кода из repairs.go собирается с vendor.
func TestRepairsCompile(t *testing.T) {
	serviceDir, err := filepath.Abs("service")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repairs {
		if len(r.Edits) == 0 {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			tmp := t.TempDir()
			if err := copyDir(serviceDir, tmp); err != nil {
				t.Fatalf("копирование service/: %v", err)
			}
			for _, e := range r.Edits {
				p := filepath.Join(tmp, e.File)
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("чтение %s: %v", e.File, err)
				}
				src := string(b)
				if !strings.Contains(src, e.From) {
					t.Fatalf("в %s нет фрагмента %q", e.File, e.From)
				}
				dst := strings.Replace(src, e.From, e.To, 1)
				if err := os.WriteFile(p, []byte(dst), 0o644); err != nil {
					t.Fatalf("запись %s: %v", e.File, err)
				}
			}
			cmd := exec.Command("go", "build", "-mod=vendor", "-o", filepath.Join(tmp, "billing"), ".")
			cmd.Dir = tmp
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("сборка не прошла: %v\n%s", err, out)
			}
		})
	}
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode())
	})
}
