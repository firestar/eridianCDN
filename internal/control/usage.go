package control

import apiv1 "meridian/api/v1"

// deliveredUsage keeps the usage reports for services in snap (the node's
// desired snapshot), so an edge can only meter services it was given.
// Usage of a service removed from the snapshot after the edge's last
// report is dropped.
func deliveredUsage(snap *apiv1.ClusterSnapshot, usage []apiv1.ServiceUsage) []apiv1.ServiceUsage {
	if snap == nil || len(usage) == 0 {
		return nil
	}
	have := make(map[string]bool, len(snap.Services))
	for _, sv := range snap.Services {
		have[sv.ServiceID] = true
	}
	var out []apiv1.ServiceUsage
	for _, u := range usage {
		if have[u.ServiceID] {
			out = append(out, u)
		}
	}
	return out
}

// usageReports collects usage counters, dropping any the controller would
// refuse so one bad entry never stops heartbeats.
func (a *Agent) usageReports() []apiv1.ServiceUsage {
	if a.Usage == nil {
		return nil
	}
	var out []apiv1.ServiceUsage
	seen := map[string]bool{}
	for _, u := range a.Usage() {
		if len(out) >= apiv1.MaxUsageReports || seen[u.ServiceID] || apiv1.ValidateID(u.ServiceID, apiv1.PrefixService) != nil {
			continue
		}
		seen[u.ServiceID] = true
		out = append(out, u)
	}
	return out
}
