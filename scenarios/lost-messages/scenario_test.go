package lostmessages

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
	mode         string
	seq          uint64
	accepted     map[string]bool
	inFlight     int64
	ackFloor     uint64
	noAck        bool
	earlyAck     bool
	ackNone      bool
	stuck        bool
	partialDrop  bool
	crashDrop    bool
	inFlightDrop bool
	noDeliver    bool
	killed       bool
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		mode:     "normal",
		accepted: map[string]bool{},
	}
}

func (e *fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return scenario.Stats{}, nil
}

func (e *fakeEnv) Do(_ context.Context, method, path, body string, _ ...scenario.Header) (int, []byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if method != http.MethodPost || path != "/orders" {
		return http.StatusNotFound, nil, nil
	}
	var req struct {
		OrderID string `json:"order_id"`
	}
	_ = json.Unmarshal([]byte(body), &req)
	e.seq++
	seq := e.seq
	oid := req.OrderID
	switch e.mode {
	case "normal":
		if !e.noDeliver {
			e.accepted[oid] = true
			if !e.noAck && !e.ackNone {
				e.ackFloor = seq
			}
		}
	case "error503":
		if e.earlyAck {
			e.ackFloor = seq
		}
	case "flaky-once":
		if !e.noDeliver && (!e.partialDrop || seq%2 == 0) {
			e.accepted[oid] = true
			e.ackFloor = seq
		}
	case "slow":
		e.inFlight = inFlightTarget
		if !e.noDeliver && !e.inFlightDrop {
			e.accepted[oid] = true
		}
	}
	b, _ := json.Marshal(orderResp{OrderID: oid, StreamSeq: seq, Status: "queued"})
	return http.StatusAccepted, b, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "warehouse-normal":
		prev := e.mode
		e.mode = "normal"
		e.inFlight = 0
		if prev == "error503" && !e.earlyAck && !e.stuck && !e.noDeliver && (!e.killed || !e.crashDrop) {
			// Имитируем доставку всех отложенных заказов из последних батчей.
			for i := range outageCount {
				e.accepted[fmt.Sprintf("%s-%02d", e.lastPrefix(), i)] = true
			}
		}
		return "ok", nil
	case "warehouse-error503":
		e.mode = "error503"
		e.killed = false
		return "ok", nil
	case "warehouse-flaky-once":
		e.mode = "flaky-once"
		return "ok", nil
	case "warehouse-slow":
		e.mode = "slow"
		e.killed = false
		return "ok", nil
	case "warehouse-stats":
		b, _ := json.Marshal(warehouseStats{Accepted: len(e.accepted), InFlight: e.inFlight, Mode: e.mode})
		return string(b), nil
	case "warehouse-accepted":
		var sb strings.Builder
		for id := range e.accepted {
			sb.WriteString(id)
			sb.WriteByte('\n')
		}
		return sb.String(), nil
	case "nats-jsz":
		j := jszResponse{}
		j.AccountDetails = append(j.AccountDetails, struct {
			StreamDetail []struct {
				Name           string        `json:"name"`
				ConsumerDetail []jszConsumer `json:"consumer_detail"`
			} `json:"stream_detail"`
		}{})
		c := jszConsumer{Name: "fulfillment"}
		if e.ackNone {
			c.Config.AckPolicy = "none"
		} else {
			c.Config.AckPolicy = "explicit"
		}
		c.Delivered.StreamSeq = e.seq
		c.AckFloor.StreamSeq = e.ackFloor
		if (e.mode == "error503" || e.stuck) && !e.earlyAck && !e.ackNone {
			c.NumAckPending = outageCount
		}
		j.AccountDetails[0].StreamDetail = append(j.AccountDetails[0].StreamDetail, struct {
			Name           string        `json:"name"`
			ConsumerDetail []jszConsumer `json:"consumer_detail"`
		}{Name: "ORDERS", ConsumerDetail: []jszConsumer{c}})
		b, _ := json.Marshal(j)
		return string(b), nil
	case "kill-worker":
		e.killed = true
		return "1", nil
	}
	return "", fmt.Errorf("нет действия %s", name)
}

func (e *fakeEnv) lastPrefix() string { return "" }

type trackingEnv struct {
	*fakeEnv
	pending []string
}

func newTrackingEnv() *trackingEnv {
	return &trackingEnv{fakeEnv: newCleanEnv()}
}

func (e *trackingEnv) Do(ctx context.Context, method, path, body string, h ...scenario.Header) (int, []byte, error) {
	st, raw, err := e.fakeEnv.Do(ctx, method, path, body, h...)
	if err == nil && st == http.StatusAccepted {
		var req struct {
			OrderID string `json:"order_id"`
		}
		_ = json.Unmarshal([]byte(body), &req)
		e.mu.Lock()
		if e.mode == "error503" || e.mode == "slow" {
			e.pending = append(e.pending, req.OrderID)
		}
		e.mu.Unlock()
	}
	return st, raw, err
}

func (e *trackingEnv) Action(ctx context.Context, name string) (string, error) {
	if name == "warehouse-normal" {
		e.mu.Lock()
		prev := e.mode
		e.mode = "normal"
		e.inFlight = 0
		deliver := !e.noDeliver && !e.stuck
		if prev == "error503" && (e.earlyAck || (e.killed && e.crashDrop)) {
			deliver = false
		}
		if prev == "slow" && e.killed && e.inFlightDrop {
			deliver = false
		}
		if deliver {
			for _, id := range e.pending {
				e.accepted[id] = true
			}
			e.ackFloor = e.seq
		}
		e.pending = nil
		e.mu.Unlock()
		return "ok", nil
	}
	return e.fakeEnv.Action(ctx, name)
}

func shortTimers(t *testing.T) {
	t.Helper()
	o1, o2, o3, o4, o5, o6 := deliveryTimeout, pollEvery, outageHold, crashOutageHold, inFlightTimeout, inFlightPoll
	deliveryTimeout = 30 * time.Millisecond
	pollEvery = 5 * time.Millisecond
	outageHold = 5 * time.Millisecond
	crashOutageHold = 5 * time.Millisecond
	inFlightTimeout = 30 * time.Millisecond
	inFlightPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		deliveryTimeout, pollEvery, outageHold, crashOutageHold, inFlightTimeout, inFlightPoll = o1, o2, o3, o4, o5, o6
	})
}

func TestChecksAndHints(t *testing.T) {
	shortTimers(t)

	t.Run("все 5 проверок проходят на чистом окружении", func(t *testing.T) {
		env := newTrackingEnv()
		for _, chk := range New().Checks {
			if res := chk.Run(context.Background(), env); !res.Pass {
				t.Fatalf("%s: %+v", chk.Name, res)
			}
		}
	})

	t.Run("заглушка ловится на baseline", func(t *testing.T) {
		env := newTrackingEnv()
		env.noDeliver = true
		if res := checkBaseline(context.Background(), env); res.Pass || res.Hint != hintNotDelivered {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("удалённый Ack без подтверждения ловится на baseline", func(t *testing.T) {
		env := newTrackingEnv()
		env.noAck = true
		if res := checkBaseline(context.Background(), env); res.Pass || res.Hint != hintNoAck {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("AckNone проходит baseline и ловится на checkWarehouseFailure", func(t *testing.T) {
		env := newTrackingEnv()
		env.ackNone = true
		if res := checkBaseline(context.Background(), env); !res.Pass {
			t.Fatalf("baseline: %+v", res)
		}
		if res := checkWarehouseFailure(context.Background(), env); res.Pass || res.Hint != hintEarlyAck {
			t.Fatalf("outage: %+v", res)
		}
	})

	t.Run("ранний Ack ловится по ack_floor в checkWarehouseFailure", func(t *testing.T) {
		env := newTrackingEnv()
		env.earlyAck = true
		if res := checkWarehouseFailure(context.Background(), env); res.Pass || res.Hint != hintEarlyAck {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("зависание доставки (большой AckWait) даёт hintStuckDelivery", func(t *testing.T) {
		env := newTrackingEnv()
		env.stuck = true
		if res := checkWarehouseFailure(context.Background(), env); res.Pass || res.Hint != hintStuckDelivery {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("AckAll теряет нечётные на flaky-once", func(t *testing.T) {
		env := newTrackingEnv()
		env.partialDrop = true
		if res := checkPartialFailure(context.Background(), env); res.Pass || res.Hint != hintPartialLost {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("SIGKILL при 503 теряет заказы из памяти", func(t *testing.T) {
		env := newTrackingEnv()
		env.crashDrop = true
		if res := checkCrashDuringOutage(context.Background(), env); res.Pass || res.Hint != hintLostOnCrash {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("SIGKILL в полёте теряет заказы", func(t *testing.T) {
		env := newTrackingEnv()
		env.inFlightDrop = true
		if res := checkCrashInFlight(context.Background(), env); res.Pass || res.Hint != hintLostInFlight {
			t.Fatalf("%+v", res)
		}
	})
}

// TestRepairsCompile применяет каждую починку из repairs.go к копии service/ и собирает
// бинарник с -mod=vendor: любая опечатка или unused-импорт ловится за секунды до CI.
func TestRepairsCompile(t *testing.T) {
	srcFiles := []string{"go.mod", "go.sum", "main.go", "worker.go"}
	orig := map[string]string{}
	for _, f := range srcFiles {
		b, err := os.ReadFile(filepath.Join("service", f))
		if err != nil {
			t.Fatal(err)
		}
		orig[f] = string(b)
	}
	absVendor, err := filepath.Abs(filepath.Join("service", "vendor"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repairs {
		if len(r.Edits) == 0 {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Symlink(absVendor, filepath.Join(dir, "vendor")); err != nil {
				t.Fatal(err)
			}
			cur := map[string]string{}
			for k, v := range orig {
				cur[k] = v
			}
			for _, e := range r.Edits {
				if !strings.Contains(cur[e.File], e.From) {
					t.Fatalf("в %s нет %q", e.File, e.From)
				}
				cur[e.File] = strings.Replace(cur[e.File], e.From, e.To, 1)
			}
			for k, v := range cur {
				if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "build", "-trimpath", "-mod=vendor", "-o", filepath.Join(dir, "fulfillment"), ".")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("сборка починки %q: %v\n%s", r.Name, err, out)
			}
		})
	}
}
