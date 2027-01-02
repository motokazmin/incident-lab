// Package scenarios — единственный список сюжетов. Новый сюжет: папка рядом и строка здесь.
package scenarios

import (
	"incident-lab/platform/scenario"
	dependencydown "incident-lab/scenarios/dependency-down"
	doublecharge "incident-lab/scenarios/double-charge"
	doublerun "incident-lab/scenarios/double-run"
	everythingfreezes "incident-lab/scenarios/everything-freezes"
	failingorders "incident-lab/scenarios/failing-orders"
	fiveseconddelay "incident-lab/scenarios/five-second-delay"
	heavyreports "incident-lab/scenarios/heavy-reports"
	keepsrestarting "incident-lab/scenarios/keeps-restarting"
	lateemails "incident-lab/scenarios/late-emails"
	lostmessages "incident-lab/scenarios/lost-messages"
	periodicspikes "incident-lab/scenarios/periodic-spikes"
	pgbouncererrors "incident-lab/scenarios/pgbouncer-errors"
	poolexhausted "incident-lab/scenarios/pool-exhausted"
	sharedratelimit "incident-lab/scenarios/shared-rate-limit"
	sloworders "incident-lab/scenarios/slow-orders"
	slowstock "incident-lab/scenarios/slow-stock"
	wontrecover "incident-lab/scenarios/wont-recover"
)

// All возвращает все сюжеты.
func All() []scenario.Scenario {
	return []scenario.Scenario{
		poolexhausted.New(),
		sloworders.New(),
		keepsrestarting.New(),
		failingorders.New(),
		lateemails.New(),
		heavyreports.New(),
		periodicspikes.New(),
		slowstock.New(),
		wontrecover.New(),
		dependencydown.New(),
		doublecharge.New(),
		everythingfreezes.New(),
		sharedratelimit.New(),
		lostmessages.New(),
		pgbouncererrors.New(),
		fiveseconddelay.New(),
		doublerun.New(),
	}
}
