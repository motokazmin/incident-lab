package doublecharge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"incident-lab/platform/scenario"
)

type fakePayment struct {
	paymentID   int64
	accountID   int64
	customerID  int64
	amountCents int64
	chargeID    string
}

type fakeEnv struct {
	mu              sync.Mutex
	mode            string
	nextPaymentID   int64
	nextChargeID    int64
	totalCharges    int64
	totalAmount     int64
	inFlight        int64
	recent          []string
	balances        map[int64]int64
	idem            map[string]fakePayment
	doubleCharge    bool
	doubleBalance   bool
	always409       bool
	stick503        bool
	stuckKeys       map[string]bool
	swallow503      bool
	forgetOnRestart bool
	dedupByAccount  bool
	seenAccount     map[int64]fakePayment
	fakeChargeID    bool
	globalSlow      bool
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		mode:      "normal",
		balances:  map[int64]int64{},
		idem:      map[string]fakePayment{},
		stuckKeys: map[string]bool{},
		seenAccount: map[int64]fakePayment{},
	}
}

func (e *fakeEnv) Do(ctx context.Context, method, path, body string, headers ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if method == http.MethodGet && strings.HasPrefix(path, "/accounts/") {
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/accounts/"), 10, 64)
		b, _ := json.Marshal(accountResp{AccountID: id, CustomerID: id, BalanceCents: e.balances[id]})
		return http.StatusOK, b, nil
	}
	if method != http.MethodPost || path != "/payments" {
		return http.StatusNotFound, nil, nil
	}

	var key string
	for _, h := range headers {
		if strings.EqualFold(h.Name, "Idempotency-Key") {
			key = h.Value
		}
	}
	var req struct {
		AccountID   int64 `json:"account_id"`
		CustomerID  int64 `json:"customer_id"`
		AmountCents int64 `json:"amount_cents"`
	}
	_ = json.Unmarshal([]byte(body), &req)

	if e.stuckKeys[key] {
		return http.StatusConflict, []byte(`{"error":"stuck"}`), nil
	}

	if e.dedupByAccount {
		if prev, ok := e.seenAccount[req.AccountID]; ok {
			b, _ := json.Marshal(paymentResp{
				PaymentID: prev.paymentID, AccountID: prev.accountID, CustomerID: prev.customerID,
				AmountCents: prev.amountCents, ChargeID: prev.chargeID, Status: "captured",
			})
			return http.StatusOK, b, nil
		}
	}

	if !e.doubleCharge && key != "" {
		if prev, ok := e.idem[key]; ok {
			if e.always409 {
				return http.StatusConflict, []byte(`{"error":"duplicate"}`), nil
			}
			if e.doubleBalance {
				e.balances[req.AccountID] += req.AmountCents
			}
			b, _ := json.Marshal(paymentResp{
				PaymentID: prev.paymentID, AccountID: prev.accountID, CustomerID: prev.customerID,
				AmountCents: prev.amountCents, ChargeID: prev.chargeID, Status: "captured",
			})
			return http.StatusOK, b, nil
		}
	}

	if e.mode == "fail503" {
		if e.stick503 {
			e.stuckKeys[key] = true
		}
		if e.swallow503 {
			return http.StatusOK, []byte(`{"status":"queued"}`), nil
		}
		return http.StatusServiceUnavailable, []byte(`{"error":"psp down"}`), nil
	}

	e.nextPaymentID++
	pid := e.nextPaymentID
	var cid string
	if e.fakeChargeID {
		cid = "ch_fake_999"
	} else {
		e.nextChargeID++
		cid = fmt.Sprintf("ch_%06d", e.nextChargeID)
		e.totalCharges++
		e.totalAmount += req.AmountCents
		e.recent = append(e.recent, fmt.Sprintf("%s %d %d", cid, req.AccountID, req.AmountCents))
		if len(e.recent) > 150 {
			e.recent = e.recent[len(e.recent)-150:]
		}
	}
	e.balances[req.AccountID] += req.AmountCents
	fp := fakePayment{
		paymentID: pid, accountID: req.AccountID, customerID: req.CustomerID,
		amountCents: req.AmountCents, chargeID: cid,
	}
	if key != "" {
		e.idem[key] = fp
	}
	e.seenAccount[req.AccountID] = fp
	b, _ := json.Marshal(paymentResp{
		PaymentID: pid, AccountID: req.AccountID, CustomerID: req.CustomerID,
		AmountCents: req.AmountCents, ChargeID: cid, Status: "captured",
	})
	return http.StatusCreated, b, nil
}

func (e *fakeEnv) RunLoad(_ context.Context, p scenario.LoadProfile, d time.Duration) (scenario.Stats, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := p.RatePerSec * int(d.Seconds())
	if e.globalSlow {
		return scenario.Stats{Sent: n, OK: n / 2, Failed: n - n/2, P95: 1500 * time.Millisecond}, nil
	}
	amt := int64(1300)
	if len(p.Requests) > 0 && strings.Contains(p.Requests[0].Body, "1200") {
		amt = 1200
	}
	e.totalCharges += int64(n)
	e.totalAmount += int64(n) * amt
	return scenario.Stats{Sent: n, OK: n, Failed: 0, P95: 135 * time.Millisecond}, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "psp-normal":
		e.mode = "normal"
		return "ok", nil
	case "psp-fail-503":
		e.mode = "fail503"
		return "ok", nil
	case "psp-stats":
		return fmt.Sprintf("%d %d %d\n", e.totalCharges, e.totalAmount, e.inFlight), nil
	case "psp-recent":
		return strings.Join(e.recent, "\n"), nil
	case "restart-service":
		if e.forgetOnRestart {
			e.idem = map[string]fakePayment{}
		}
		return "ok", nil
	default:
		return "", fmt.Errorf("unknown action %q", name)
	}
}

func TestChecksBehavior(t *testing.T) {
	sc := New()
	ctx := context.Background()

	t.Run("clean passes all checks", func(t *testing.T) {
		e := newCleanEnv()
		for _, c := range sc.Checks {
			res := c.Run(ctx, e)
			if !res.Pass {
				t.Fatalf("check %q failed on clean env: %+v", c.Name, res)
			}
		}
	})

	t.Run("double charge fails sequential", func(t *testing.T) {
		e := newCleanEnv()
		e.doubleCharge = true
		res := checkSequential(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "снова списал деньги") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("double balance credit fails sequential", func(t *testing.T) {
		e := newCleanEnv()
		e.doubleBalance = true
		res := checkSequential(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "баланс счёта") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("always 409 fails sequential", func(t *testing.T) {
		e := newCleanEnv()
		e.always409 = true
		res := checkSequential(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "прежними") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("fake charge_id fails sequential", func(t *testing.T) {
		e := newCleanEnv()
		e.fakeChargeID = true
		res := checkSequential(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "заглушкой") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("dedup by account fails distinct", func(t *testing.T) {
		e := newCleanEnv()
		e.dedupByAccount = true
		res := checkDistinctSameAmount(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "Idempotency-Key") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("global lock fails throughput", func(t *testing.T) {
		e := newCleanEnv()
		e.globalSlow = true
		res := checkThroughput(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "глобальный мьютекс") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("stuck 503 fails psp failure", func(t *testing.T) {
		e := newCleanEnv()
		e.stick503 = true
		res := checkPSPFailure(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "освободить ключ") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("swallow 503 fails psp failure", func(t *testing.T) {
		e := newCleanEnv()
		e.swallow503 = true
		res := checkPSPFailure(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "вернуть ошибку") {
			t.Fatalf("unexpected: %+v", res)
		}
	})

	t.Run("in-memory forgets on restart fails durable", func(t *testing.T) {
		e := newCleanEnv()
		e.forgetOnRestart = true
		res := checkDurable(ctx, e)
		if res.Pass || !strings.Contains(res.Hint, "в PostgreSQL") {
			t.Fatalf("unexpected: %+v", res)
		}
	})
}

// TestRepairsCompile проверяет, что каждая правка из repairs.go компилируется без сети (vendor).
func TestRepairsCompile(t *testing.T) {
	srcDir, err := filepath.Abs("service")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repairs {
		if len(r.Edits) == 0 {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			tmp := t.TempDir()
			if err := copyDir(srcDir, tmp); err != nil {
				t.Fatal(err)
			}
			for _, ed := range r.Edits {
				p := filepath.Join(tmp, ed.File)
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				s := string(b)
				if !strings.Contains(s, ed.From) {
					t.Fatalf("нет фрагмента в %s: %q", ed.File, ed.From)
				}
				if err := os.WriteFile(p, []byte(strings.Replace(s, ed.From, ed.To, 1)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "build", "-mod=vendor", "-o", filepath.Join(tmp, "payments"), ".")
			cmd.Dir = tmp
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("не собралось (%v):\n%s", err, string(out))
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
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode())
	})
}
