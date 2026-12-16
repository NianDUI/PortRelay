package main

import "time"

type bulkRole string

const (
	roleMain   bulkRole = "main"
	roleAssist bulkRole = "assist"
	roleBackup bulkRole = "backup"
)

func (r bulkRole) valid() bool {
	switch r {
	case "", "auto", roleMain, roleAssist, roleBackup:
		return true
	}
	return false
}
func (r bulkRole) tier() int {
	switch r {
	case roleMain:
		return 0
	case roleAssist:
		return 2
	case roleBackup:
		return 3
	}
	return 1
}

// A busy main path gets time to drain its TCP window before a lower tier
// takes over. Idle lanes and lanes making progress are always usable.
func (l *bondLane) tier(now time.Time) int {
	if l.preferred {
		return 0
	}
	t := l.role.tier()
	if l.inFlight > 0 && !l.progress.IsZero() && now.Sub(l.progress) > max(time.Second, min(2500*time.Millisecond, 2*l.rtt)) {
		return 4
	}
	return t
}
func servingTier(lanes map[string]*bondLane, now time.Time) int {
	tier := 4
	for _, l := range lanes {
		tier = min(tier, l.tier(now))
	}
	return tier
}
func hasMain(list []*pool) bool {
	for _, p := range list {
		if p.BulkRole == roleMain {
			return true
		}
	}
	return false
}
