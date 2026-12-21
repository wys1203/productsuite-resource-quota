package metrics

import "github.com/prometheus/client_golang/prometheus"

type descs struct {
	suiteHard, suiteUsed, suiteUtilization, suitePool, suiteFloorTotal                                       *prometheus.Desc
	suiteFloorBudgetRatio, suiteBaseline, suiteFloorDemandRatio, suiteOvershoot, suiteMembers, suiteExcluded *prometheus.Desc
	suiteCondition, degraded, syncMode                                                                       *prometheus.Desc
	nsUsed, nsHard, nsDemand, nsGranted, nsGateBlocked                                                       *prometheus.Desc
	committedRatio, orphans, duplicates                                                                      *prometheus.Desc
}

const labelSuite = "suite"

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("psrq_"+name, help, labels, nil)
}

func newDescs() descs {
	sr := []string{labelSuite, "resource"}
	nsr := []string{labelSuite, "namespace", "resource"}
	return descs{
		suiteHard:             desc("suite_hard", "Suite quota ceiling (spec.hard).", sr...),
		suiteUsed:             desc("suite_used", "Sum of member namespaces' used.", sr...),
		suiteUtilization:      desc("suite_utilization_ratio", "used/hard. Not emitted when hard is 0.", sr...),
		suitePool:             desc("suite_pool_remaining", "Remaining shared pool (unused floors excluded).", sr...),
		suiteFloorTotal:       desc("suite_floor_total", "Sum of granted floors.", sr...),
		suiteFloorBudgetRatio: desc("suite_floor_budget_ratio", "Sum of granted floors / (hard x floorRatio).", sr...),
		suiteBaseline:         desc("suite_baseline_total", "Sum of member baselines (replicas x pod resources, surge excluded).", sr...),
		suiteFloorDemandRatio: desc("suite_floor_demand_ratio", "Sum of floor demand / hard: the minimum floorRatio that would grant every member in full.", sr...),
		suiteOvershoot:        desc("suite_overshoot", "max(used - hard, 0).", sr...),
		suiteMembers:          desc("suite_member_count", "Member namespaces.", labelSuite),
		suiteExcluded:         desc("suite_excluded_count", "Excluded namespaces.", labelSuite),
		suiteCondition:        desc("suite_condition", "1 when the condition is True.", labelSuite, "type"),
		degraded:              desc("floor_derivation_degraded", "1 while floor derivation is degraded.", labelSuite, "reason"),
		syncMode:              desc("sync_mode", "Adaptive sync mode: 0 relaxed, 1 tight.", labelSuite),
		nsUsed:                desc("namespace_used", "Namespace usage.", nsr...),
		nsHard:                desc("namespace_hard", "Managed ResourceQuota hard.", nsr...),
		nsDemand:              desc("namespace_floor_demand", "Floor demand derived from workload declarations.", nsr...),
		nsGranted:             desc("namespace_floor_granted", "Floor granted.", nsr...),
		nsGateBlocked:         desc("namespace_floor_gate_blocked", "1 when the gate is blocking a floor increase.", labelSuite, "namespace", "gate"),
		committedRatio:        desc("cluster_committed_ratio", "Sum of PSRQ hard / (allocatable x factor).", "resource", "kind"),
		orphans:               desc("orphan_namespaces", "Namespaces carrying the suite label with no matching PSRQ."),
		duplicates:            desc("duplicate_suite_conflicts", "Duplicate PSRQs ignored by the defensive check."),
	}
}

func (d descs) all() []*prometheus.Desc {
	return []*prometheus.Desc{
		d.suiteHard, d.suiteUsed, d.suiteUtilization, d.suitePool, d.suiteFloorTotal, d.suiteFloorBudgetRatio, d.suiteBaseline, d.suiteFloorDemandRatio,
		d.suiteOvershoot, d.suiteMembers, d.suiteExcluded, d.suiteCondition, d.degraded, d.syncMode,
		d.nsUsed, d.nsHard, d.nsDemand, d.nsGranted, d.nsGateBlocked,
		d.committedRatio, d.orphans, d.duplicates,
	}
}
