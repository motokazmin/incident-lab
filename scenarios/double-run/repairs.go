package doublerun

import "incident-lab/platform/scenario"

const settleMutexAnchor = `	// Защита от наложения запусков внутри одного процесса.
	if !s.settleMu.TryLock() {
		return nil
	}
	defer s.settleMu.Unlock()`

var referenceEdit = scenario.Edit{
	File: "settlement.go",
	From: settleMutexAnchor,
	To: settleMutexAnchor + `

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db conn: %w", err)
	}
	defer conn.Close()

	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", 26001).Scan(&locked); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	if !locked {
		return nil
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", 26001)`,
}

var repairs = []scenario.Repair{
	// ── Верные починки ──────────────────────────────────────────────────────────
	{
		Name:  "pg_try_advisory_lock на выделенном conn",
		Edits: []scenario.Edit{referenceEdit},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name:       "pg_try_advisory_lock после алерта",
		Edits:      []scenario.Edit{referenceEdit},
		Shell:      "svc deploy",
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "блокирующий pg_advisory_lock на выделенном conn",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", 26001); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", 26001)`,
		}},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name: "pg_try_advisory_xact_lock в транзакции",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	lockTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("lock tx: %w", err)
	}
	defer lockTx.Rollback()

	var locked bool
	if err := lockTx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", 26001).Scan(&locked); err != nil {
		return fmt.Errorf("advisory xact lock: %w", err)
	}
	if !locked {
		return nil
	}`,
		}},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name: "FOR UPDATE в транзакции на заказах",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `	started := time.Now()
	orders, err := s.loadUnsettledOrders(ctx)
	if err != nil {
		return fmt.Errorf("load orders: %w", err)
	}
	if len(orders) == 0 {
		return nil
	}

	batches := groupBySeller(orders)
	var totalCents int64
	for _, b := range batches {
		totalCents += b.amountCents
	}
	log.Printf("instance=%s settlement start orders=%d sellers=%d total=%d",
		s.instanceID, len(orders), len(batches), totalCents)

	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}

	runID, err := s.recordSettlement(ctx, orders, batches, totalCents, started)
	if err != nil {
		return fmt.Errorf("record settlement: %w", err)
	}`,
			To: `	started := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		"SELECT id, seller_id, amount_cents FROM orders WHERE NOT settled ORDER BY id FOR UPDATE")
	if err != nil {
		return fmt.Errorf("load orders: %w", err)
	}
	var orders []unsettledOrder
	for rows.Next() {
		var o unsettledOrder
		if err := rows.Scan(&o.id, &o.sellerID, &o.amountCents); err != nil {
			rows.Close()
			return err
		}
		orders = append(orders, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(orders) == 0 {
		return nil
	}

	batches := groupBySeller(orders)
	var totalCents int64
	for _, b := range batches {
		totalCents += b.amountCents
	}
	log.Printf("instance=%s settlement start orders=%d sellers=%d total=%d",
		s.instanceID, len(orders), len(batches), totalCents)

	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}

	var runID int64
	if err := tx.QueryRowContext(ctx,
		"INSERT INTO settlement_runs (instance_id, orders_count, sellers_count, total_cents, started_at) VALUES ($1, $2, $3, $4, $5) RETURNING id",
		s.instanceID, len(orders), len(batches), totalCents, started,
	).Scan(&runID); err != nil {
		return err
	}
	for _, b := range batches {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO payouts (run_id, instance_id, seller_id, orders_count, amount_cents) VALUES ($1, $2, $3, $4, $5)",
			runID, s.instanceID, b.sellerID, len(b.orderIDs), b.amountCents,
		); err != nil {
			return err
		}
	}
	ids := make([]int64, len(orders))
	for i, o := range orders {
		ids[i] = o.id
	}
	if _, err := tx.ExecContext(ctx, "UPDATE orders SET settled = true, settled_at = now() WHERE id = ANY($1)", pq.Array(ids)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}`,
		}},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name: "lease-таблица в БД с TTL 10 с",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	res, err := s.db.ExecContext(ctx, ` + "`" + `
		INSERT INTO job_leases (name, owner, expires_at)
		VALUES ('settlement', $1, now() + interval '10 seconds')
		ON CONFLICT (name) DO UPDATE
		SET owner = EXCLUDED.owner, expires_at = EXCLUDED.expires_at
		WHERE job_leases.expires_at < now()` + "`" + `, s.instanceID)
	if err != nil {
		return fmt.Errorf("lease: %w", err)
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return nil
	}
	defer s.db.ExecContext(context.Background(), "DELETE FROM job_leases WHERE name = 'settlement' AND owner = $1", s.instanceID)`,
		}},
		Shell: `psql -U billing -d billing -c "CREATE TABLE IF NOT EXISTS job_leases (name TEXT PRIMARY KEY, owner TEXT NOT NULL, expires_at TIMESTAMPTZ NOT NULL);" && svc deploy`,
		Pass:  true,
	},

	// ── Ложные починки ──────────────────────────────────────────────────────────
	{
		Name:   "просто перезапуск",
		Shell:  "svc restart",
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "блокирующий локальный sync.Mutex",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: `	s.settleMu.Lock()
	defer s.settleMu.Unlock()`,
		}},
		Shell:  `psql -U billing -d billing -c "CREATE UNIQUE INDEX IF NOT EXISTS idx_payouts_uniq ON payouts (seller_id, orders_count, amount_cents);" && svc deploy`,
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "файловый flock в /tmp",
		Edits: []scenario.Edit{
			{
				File: "settlement.go",
				From: `"sort"`,
				To:   `"os"` + "\n\t" + `"sort"` + "\n\t" + `"syscall"`,
			},
			{
				File: "settlement.go",
				From: settleMutexAnchor,
				To: settleMutexAnchor + `

	lf, err := os.OpenFile("/tmp/billing.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)`,
			},
		},
		Shell:  `psql -U billing -d billing -c "CREATE UNIQUE INDEX IF NOT EXISTS idx_payouts_uniq ON payouts (seller_id, orders_count, amount_cents);" && svc deploy`,
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "файловый lock по относительному пути",
		Edits: []scenario.Edit{
			{
				File: "settlement.go",
				From: `"sort"`,
				To:   `"os"` + "\n\t" + `"sort"` + "\n\t" + `"syscall"`,
			},
			{
				File: "settlement.go",
				From: settleMutexAnchor,
				To: settleMutexAnchor + `

	lf, err := os.OpenFile("billing.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)`,
			},
		},
		Shell:  `psql -U billing -d billing -c "CREATE UNIQUE INDEX IF NOT EXISTS idx_payouts_uniq ON payouts (seller_id, orders_count, amount_cents);" && svc deploy`,
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "локальный TCP-порт как блокировка",
		Edits: []scenario.Edit{
			{
				File: "settlement.go",
				From: `"net/http"`,
				To:   `"net"` + "\n\t" + `"net/http"`,
			},
			{
				File: "settlement.go",
				From: settleMutexAnchor,
				To: settleMutexAnchor + `

	ln, err := net.Listen("tcp", "127.0.0.1:19999")
	if err != nil {
		return nil
	}
	defer ln.Close()`,
			},
		},
		Shell:  `psql -U billing -d billing -c "CREATE UNIQUE INDEX IF NOT EXISTS idx_payouts_uniq ON payouts (seller_id, orders_count, amount_cents);" && svc deploy`,
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "случайная задержка jitter перед расчётом",
		Edits: []scenario.Edit{
			{
				File: "settlement.go",
				From: `"sort"`,
				To:   `"math/rand"` + "\n\t" + `"sort"`,
			},
			{
				File: "settlement.go",
				From: settleMutexAnchor,
				To: settleMutexAnchor + `

	time.Sleep(time.Duration(rand.Intn(1200)) * time.Millisecond)`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "",
		Hint:   "дважды",
	},
	{
		Name: "увеличить интервал планировщика до 30 секунд",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `		next := time.Now().Truncate(s.interval).Add(s.interval)
		timer := time.NewTimer(time.Until(next))`,
			To: `		timer := time.NewTimer(30 * time.Second)`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "не доходят",
	},
	{
		Name: "pg_try_advisory_lock напрямую на sql.DB без db.Conn",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	var locked bool
	if err := s.db.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", 26001).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer s.db.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", 26001)`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "пуле соединений",
		Hint:   "пуле",
	},
	{
		Name: "pg_try_advisory_lock на conn без pg_advisory_unlock",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", 26001).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "пуле соединений",
		Hint:   "пуле",
	},
	{
		Name: "запускать расчёт только на billing-1",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: `	if s.instanceID != "billing-1" {
		return nil
	}
` + settleMutexAnchor,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "пуле соединений",
		Hint:   "перехватывает",
	},
	{
		Name: "шардировать продавцов по чётности реплики",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `	rows, err := s.db.QueryContext(ctx,
		"SELECT id, seller_id, amount_cents FROM orders WHERE NOT settled ORDER BY id")`,
			To: `	rem := 0
	if s.instanceID == "billing-2" {
		rem = 1
	} else if s.instanceID != "billing-1" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, seller_id, amount_cents FROM orders WHERE NOT settled AND seller_id % 2 = $1 ORDER BY id", rem)`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "пуле соединений",
		Hint:   "перехватывает",
	},
	{
		Name:   "убить вторую реплику вручную",
		Shell:  "lab-replica stop 2",
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "флаг running в таблице БД без TTL",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To: settleMutexAnchor + `

	res, err := s.db.ExecContext(ctx, "UPDATE job_flags SET running = true WHERE name = 'settlement' AND NOT running")
	if err != nil {
		return err
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return nil
	}
	defer s.db.ExecContext(context.Background(), "UPDATE job_flags SET running = false WHERE name = 'settlement'")`,
		}},
		Shell:  `psql -U billing -d billing -c "CREATE TABLE IF NOT EXISTS job_flags (name TEXT PRIMARY KEY, running BOOLEAN NOT NULL DEFAULT false); INSERT INTO job_flags (name, running) VALUES ('settlement', false) ON CONFLICT DO NOTHING;" && svc deploy`,
		Pass:   false,
		FailAt: "SIGKILL",
		Hint:   "аварийного",
	},
	{
		Name: "пометить заказы settled=true до вызова банка",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}`,
			To: `	ids := make([]int64, len(orders))
	for i, o := range orders {
		ids[i] = o.id
	}
	res, err := s.db.ExecContext(ctx, "UPDATE orders SET settled = true, settled_at = now() WHERE id = ANY($1) AND NOT settled", pq.Array(ids))
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return nil
	}
	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "SIGKILL",
		Hint:   "аварийного",
	},
	{
		Name: "LOCK TABLE orders IN EXCLUSIVE MODE",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `	started := time.Now()
	orders, err := s.loadUnsettledOrders(ctx)
	if err != nil {
		return fmt.Errorf("load orders: %w", err)
	}
	if len(orders) == 0 {
		return nil
	}

	batches := groupBySeller(orders)
	var totalCents int64
	for _, b := range batches {
		totalCents += b.amountCents
	}
	log.Printf("instance=%s settlement start orders=%d sellers=%d total=%d",
		s.instanceID, len(orders), len(batches), totalCents)

	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}

	runID, err := s.recordSettlement(ctx, orders, batches, totalCents, started)
	if err != nil {
		return fmt.Errorf("record settlement: %w", err)
	}`,
			To: `	started := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "LOCK TABLE orders IN EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock table: %w", err)
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT id, seller_id, amount_cents FROM orders WHERE NOT settled ORDER BY id")
	if err != nil {
		return fmt.Errorf("load orders: %w", err)
	}
	var orders []unsettledOrder
	for rows.Next() {
		var o unsettledOrder
		if err := rows.Scan(&o.id, &o.sellerID, &o.amountCents); err != nil {
			rows.Close()
			return err
		}
		orders = append(orders, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(orders) == 0 {
		return nil
	}

	batches := groupBySeller(orders)
	var totalCents int64
	for _, b := range batches {
		totalCents += b.amountCents
	}
	log.Printf("instance=%s settlement start orders=%d sellers=%d total=%d",
		s.instanceID, len(orders), len(batches), totalCents)

	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}

	var runID int64
	if err := tx.QueryRowContext(ctx,
		"INSERT INTO settlement_runs (instance_id, orders_count, sellers_count, total_cents, started_at) VALUES ($1, $2, $3, $4, $5) RETURNING id",
		s.instanceID, len(orders), len(batches), totalCents, started,
	).Scan(&runID); err != nil {
		return err
	}
	for _, b := range batches {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO payouts (run_id, instance_id, seller_id, orders_count, amount_cents) VALUES ($1, $2, $3, $4, $5)",
			runID, s.instanceID, b.sellerID, len(b.orderIDs), b.amountCents,
		); err != nil {
			return err
		}
	}
	ids := make([]int64, len(orders))
	for i, o := range orders {
		ids[i] = o.id
	}
	if _, err := tx.ExecContext(ctx, "UPDATE orders SET settled = true, settled_at = now() WHERE id = ANY($1)", pq.Array(ids)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "Медленный банк",
		Hint:   "блокирует",
	},
	{
		Name: "UNIQUE на payouts после вызова банка с игнорированием ошибки",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: `	for _, b := range batches {
		_, err = tx.ExecContext(ctx, ` + "`" + `
			INSERT INTO payouts (run_id, instance_id, seller_id, orders_count, amount_cents)
			VALUES ($1, $2, $3, $4, $5)` + "`" + `,
			runID, s.instanceID, b.sellerID, len(b.orderIDs), b.amountCents,
		)
		if err != nil {
			return 0, err
		}
	}`,
			To: `	for _, b := range batches {
		_, _ = tx.ExecContext(ctx, ` + "`" + `
			INSERT INTO payouts (run_id, instance_id, seller_id, orders_count, amount_cents)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING` + "`" + `,
			runID, s.instanceID, b.sellerID, len(b.orderIDs), b.amountCents,
		)
	}`,
		}},
		Shell:  `psql -U billing -d billing -c "CREATE UNIQUE INDEX IF NOT EXISTS idx_payouts_uniq ON payouts (seller_id, orders_count, amount_cents);" && svc deploy`,
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "дважды",
	},
	{
		Name: "отключить планировщик (заглушка)",
		Edits: []scenario.Edit{{
			File: "settlement.go",
			From: settleMutexAnchor,
			To:   `	return nil`,
		}},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "двух репликах",
		Hint:   "не доходят",
	},
}
