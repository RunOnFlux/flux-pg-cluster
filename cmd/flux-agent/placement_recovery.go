package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/RunOnFlux/flux-pg-cluster/internal/config"
	"github.com/RunOnFlux/flux-pg-cluster/internal/etcdmgr"
	pkglog "github.com/RunOnFlux/flux-pg-cluster/internal/log"
)

const placementCohortFile = "/var/lib/etcd/.flux-placement-cohort.json"

type placementCohort struct {
	Protocol int      `json:"protocol"`
	Source   string   `json:"source"`
	App      string   `json:"app"`
	Scope    string   `json:"scope"`
	SystemID string   `json:"system_id"`
	Voters   []string `json:"voters"`
	Covered  []string `json:"covered"`
}

func readPlacementCohort(cfg *config.Config, id string) (placementCohort, bool) {
	var cohort placementCohort
	data, err := os.ReadFile(placementCohortFile)
	if err != nil || json.Unmarshal(data, &cohort) != nil ||
		cohort.Protocol != placementProtocol || cohort.Source != placementSource(cfg) ||
		cohort.App != cfg.AppName || cohort.Scope != cfg.PatroniScope || cohort.SystemID != id ||
		len(cohort.Voters) < 3 || !equalStrings(cohort.Voters, unionIPs(cohort.Voters)) ||
		!containsString(cohort.Voters, cfg.MyIP) {
		return placementCohort{}, false
	}
	return cohort, true
}

// Record enrollment only while the original cluster has a quorum. Old images
// can continue normal operation but cannot supply a placement guard proof.
func rememberPlacementCohort(cfg *config.Config, ec *etcdmgr.Client, members []etcdmgr.Member) {
	view, ok := readPlacementView()
	if !ok || !view.Armed || !containsString(view.IPs, cfg.MyIP) {
		return
	}
	var voters []string
	for _, member := range members {
		if member.IsLearner || member.Unstarted || member.Name == "" {
			return
		}
		ip := extractHostFromURL(member.PeerURLs)
		if member.Name != nodeNameFromIP(ip) {
			return
		}
		voters = append(voters, ip)
	}
	voters = unionIPs(voters)
	if len(voters) < 3 || !equalStrings(voters, view.IPs) || len(voters) != len(members) {
		return
	}
	id, err := expectedSystemID(cfg)
	if err != nil {
		return
	}
	previous, known := readPlacementCohort(cfg, id)
	remembered := otherIPsFromInitialCluster(cfg.EtcdInitialCluster, "")
	knownCutoffs := unionIPs(previous.Covered, splitCSV(cfg.RetiredClusterIPs))
	if known && equalStrings(previous.Voters, voters) && equalStrings(unionIPs(knownCutoffs, remembered), knownCutoffs) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.BootstrapPeerProbeTimeout+1)*time.Second)
	defer cancel()
	if err := validatePeerCluster(ctx, cfg, ec); err != nil {
		return
	}
	var peers []string
	for _, ip := range voters {
		if ip != cfg.MyIP {
			peers = append(peers, ip)
		}
	}
	covered := unionIPs(previous.Covered, voters)
	for _, result := range probeAllPeerIdentities(ctx, cfg, peers) {
		p := result.Identity
		if result.Err != nil || !p.PlacementArmed || !matchesPlacementView(cfg, p, voters) ||
			p.AppName != cfg.AppName || p.PatroniScope != cfg.PatroniScope ||
			p.NodeName != nodeNameFromIP(result.IP) || p.PostgresSystemIdentifier != id || p.IdentityError != "" {
			return
		}
		// Inherit earlier cutoff evidence from authenticated members of the
		// live quorum so a newly cloned voter can survive the next incident.
		covered = unionIPs(covered, p.PlacementCovered)
	}
	current, ok := readPlacementView()
	if !ok || !current.Armed || current.Since != view.Since || !equalStrings(current.IPs, voters) {
		return
	}
	cohort := placementCohort{
		Protocol: placementProtocol, Source: placementSource(cfg),
		App: cfg.AppName, Scope: cfg.PatroniScope, SystemID: id, Voters: voters,
		Covered: covered,
	}
	if known && equalStrings(previous.Voters, cohort.Voters) && equalStrings(previous.Covered, cohort.Covered) {
		return
	}
	data, err := json.Marshal(cohort)
	if err == nil {
		err = atomicWrite(placementCohortFile, data)
	}
	if err != nil {
		pkglog.Warnf("could not persist placement guard cohort: %v", err)
		return
	}
	pkglog.Infof("all etcd voters enrolled in the placement guard: %v", voters)
}

func matchesPlacementView(cfg *config.Config, identity nodeIdentity, ips []string) bool {
	return identity.PlacementProtocol == placementProtocol && identity.PlacementSource == placementSource(cfg) &&
		equalStrings(identity.PlacementIPs, ips)
}

func verifyPlacementTransition(cfg *config.Config, cohort placementCohort, current []string) error {
	if len(current) != len(cohort.Voters) || !containsString(current, cfg.MyIP) {
		return fmt.Errorf("replacement view differs from the enrolled placement count")
	}
	survivors := 0
	for _, ip := range cohort.Voters {
		if containsString(current, ip) {
			survivors++
		}
	}
	if survivors != 1 {
		return fmt.Errorf("automatic retirement requires one survivor of the enrolled cohort")
	}
	manualRetirements := splitCSV(cfg.RetiredClusterIPs)
	for _, ip := range manualRetirements {
		if containsString(current, ip) {
			return fmt.Errorf("placement %s is explicitly retired", ip)
		}
	}
	for _, ip := range otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName) {
		if !containsString(current, ip) && !containsString(cohort.Covered, ip) &&
			!containsString(manualRetirements, ip) {
			return fmt.Errorf("absent placement %s has no recorded write cutoff", ip)
		}
	}

	return nil
}

// A complete, independently confirmed Flux view has to stay stable longer
// than the maximum running lease before the old members may be excluded.
func discoverPlacementRecovery(cfg *config.Config) (recoveryAuthority, bool, string) {
	view, ok := readPlacementView()
	now, err := placementUptime()
	if !ok || err != nil || !view.Armed || now-view.Since < placementRecoveryDelay {
		return recoveryAuthority{}, false, "waiting for a stable replacement view and write cutoff"
	}
	id, err := expectedSystemID(cfg)
	if err != nil {
		return recoveryAuthority{}, false, err.Error()
	}
	cohort, ok := readPlacementCohort(cfg, id)
	if !ok {
		return recoveryAuthority{}, false, "no prior proof that all former voters enforce the write cutoff"
	}
	if err := verifyPlacementTransition(cfg, cohort, view.IPs); err != nil {
		return recoveryAuthority{}, false, err.Error()
	}

	var omitted []string
	for _, ip := range unionIPs(cohort.Voters, splitCSV(cfg.RetiredClusterIPs),
		otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName)) {
		if !containsString(view.IPs, ip) {
			omitted = append(omitted, ip)
		}
	}
	// A signed response from an omitted node contradicts the expected
	// shutdown. Absence of a response is only used after the lease window.
	probeTimeout := time.Duration(cfg.BootstrapPeerProbeTimeout+1) * time.Second
	retiredCtx, cancelRetired := context.WithTimeout(context.Background(), probeTimeout)
	retiredResults := probeAllPeerIdentities(retiredCtx, cfg, omitted)
	cancelRetired()
	for _, result := range retiredResults {
		if result.Err == nil {
			return recoveryAuthority{}, false, fmt.Sprintf("omitted placement %s is still serving", result.IP)
		}
	}

	filtered := *cfg
	filtered.ExpectedSystemID = id
	_, _, filtered.EtcdInitialCluster = buildEtcdTopology(&filtered, view.IPs)
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	peers := otherIPsFromInitialCluster(filtered.EtcdInitialCluster, filtered.MyName)
	results := probeAllPeerIdentities(ctx, &filtered, peers)
	for i := range results {
		result := &results[i]
		p := &result.Identity
		if result.Err != nil || !matchesPlacementView(cfg, *p, view.IPs) ||
			!p.PGDataEmpty || !p.BootstrapEtcdEmpty || p.PostgresListening ||
			(p.RememberedSystemID != "" && p.RememberedSystemID != id) {
			return recoveryAuthority{}, false, fmt.Sprintf("replacement %s lacks matching placement or empty-storage evidence", result.IP)
		}
		p.MembershipView = membershipNames(filtered.EtcdInitialCluster)
	}
	latest, ok := readPlacementView()
	if !ok || !latest.Armed || latest.Since != view.Since || !equalStrings(latest.IPs, view.IPs) {
		return recoveryAuthority{}, false, "placement view changed during recovery confirmation"
	}
	local := localNodeIdentity(&filtered)
	if local.PGDataEmpty || local.PostgresSystemIdentifier != id || local.PostgresTimeline == 0 || local.PostgresWALPosition == "" {
		return recoveryAuthority{}, false, "survivor lacks readable PostgreSQL identity or WAL position"
	}
	authority, safe, reason := evaluateRecoveryAuthority(&filtered, local, results)
	if !safe {
		return authority, false, reason
	}
	return authority, true, "Flux replacement confirmed after the former members' write cutoff"
}
