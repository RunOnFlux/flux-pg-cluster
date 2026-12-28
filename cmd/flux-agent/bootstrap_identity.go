package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RunOnFlux/flux-pg-cluster/internal/config"
	"github.com/RunOnFlux/flux-pg-cluster/internal/fluxapi"
	pkglog "github.com/RunOnFlux/flux-pg-cluster/internal/log"
	"github.com/RunOnFlux/flux-pg-cluster/internal/patroni"
)

const clusterIdentityPath = "/cluster-identity"

// nodeIdentity is deliberately small and contains no credentials. The proxy
// serves it even while Patroni is unavailable, so bootstrap and recovery can
// distinguish empty placements from preserved data that cannot currently start.
type nodeIdentity struct {
	PlacementProtocol        int               `json:"placement_protocol,omitempty"`
	PlacementSource          string            `json:"placement_source,omitempty"`
	PlacementIPs             []string          `json:"placement_ips,omitempty"`
	PlacementArmed           bool              `json:"placement_armed,omitempty"`
	PlacementCovered         []string          `json:"placement_covered,omitempty"`
	BootstrapProtocol        int               `json:"bootstrap_protocol,omitempty"`
	BootstrapEtcdEmpty       bool              `json:"bootstrap_etcd_empty,omitempty"`
	RememberedSystemID       string            `json:"remembered_system_id,omitempty"`
	PostgresListening        bool              `json:"postgres_listening,omitempty"`
	AppName                  string            `json:"app_name"`
	PatroniScope             string            `json:"patroni_scope"`
	NodeName                 string            `json:"node_name"`
	PGDataEmpty              bool              `json:"pgdata_empty"`
	PostgresSystemIdentifier string            `json:"postgres_system_id,omitempty"`
	PostgresDurableRole      string            `json:"postgres_durable_role,omitempty"`
	PostgresControlState     string            `json:"postgres_control_state,omitempty"`
	PostgresTimeline         uint64            `json:"postgres_timeline,omitempty"`
	PostgresWALPosition      string            `json:"postgres_wal_position,omitempty"`
	EtcdDataEmpty            bool              `json:"etcd_data_empty"`
	MembershipView           []string          `json:"membership_view"`
	IdentityError            string            `json:"identity_error,omitempty"`
	Join                     *replacementProof `json:"join,omitempty"`
}

type peerIdentityResult struct {
	IP       string
	Identity nodeIdentity
	Err      error
}

type recoveryAuthority struct {
	IP       string
	NodeName string
	SystemID string
}

func localNodeIdentity(cfg *config.Config) nodeIdentity {
	identity := nodeIdentity{
		BootstrapProtocol:  1,
		BootstrapEtcdEmpty: etcdDataDirectoryIsFresh("/var/lib/etcd"),
		AppName:            cfg.AppName,
		PatroniScope:       cfg.PatroniScope,
		NodeName:           cfg.MyName,
		PGDataEmpty:        directoryIsEmpty("/var/lib/postgresql/data"),
		EtcdDataEmpty:      etcdRecoveryDataEmpty("/var/lib/etcd"),
		MembershipView:     membershipNames(cfg.EtcdInitialCluster),
	}
	if view, ok := readPlacementView(); ok && containsString(view.IPs, cfg.MyIP) {
		identity.PlacementProtocol, identity.PlacementSource = placementProtocol, placementSource(cfg)
		identity.PlacementIPs, identity.PlacementArmed = view.IPs, view.Armed
	}
	if identity.PGDataEmpty {
		identity.PostgresListening = postgresListening(cfg)
	}
	// A legacy empty-state reply did not check remembered replacement identity.
	// Only the versioned, signed reply can positively authorize new creation.
	remembered := *cfg
	if err := restoreReplacementIdentity(&remembered, replacementIdentityFile); err != nil {
		identity.IdentityError = err.Error()
	}
	identity.RememberedSystemID = remembered.ExpectedSystemID
	if !identity.PGDataEmpty {
		if control, err := readLocalPGControlData(); err == nil {
			identity.PostgresSystemIdentifier = control.SystemID
			identity.PostgresControlState = control.State
			if position, err := control.recoveryPosition(); err == nil {
				identity.PostgresTimeline = position.Timeline
				identity.PostgresWALPosition = formatPostgresLSN(position.LSN)
			}
		}
		identity.PostgresDurableRole = postgresDurableRole("/var/lib/postgresql/data")
	}
	if fileExists(postgresDataDir + "/global/pg_control") {
		if _, err := expectedSystemID(cfg); err != nil {
			identity.IdentityError = err.Error()
		}
	}
	return identity
}

// A missing data directory must not be treated as an empty deployment while a
// local server still accepts connections (for example after a live mount loss).
func postgresListening(cfg *config.Config) bool {
	if cfg.PostgresPort <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(cfg.PostgresPort)), 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// postgresDurableRole reports the role encoded in PGDATA independently of
// Patroni or etcd availability. Patroni-managed replicas retain standby.signal
// (or recovery.signal during recovery), while the writable primary does not.
// An unknown/partial data directory returns an empty role and can never be used
// as positive recovery evidence.
func postgresDurableRole(dataDir string) string {
	if !dirExists(dataDir + "/global") {
		return ""
	}
	if fileExists(dataDir+"/standby.signal") || fileExists(dataDir+"/recovery.signal") {
		return "replica"
	}
	return "primary"
}

func membershipNames(initial string) []string {
	var names []string
	for _, part := range strings.Split(initial, ",") {
		name, _, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// directoryIsEmpty is deliberately strict: a partial basebackup, an etcd WAL,
// or any other leftover file is preserved-state evidence and must block a new
// epoch. Only a missing directory or a directory with zero entries is empty.
func directoryIsEmpty(path string) bool {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return true
	}
	return err == nil && len(entries) == 0
}

// etcdDataDirectoryIsFresh applies the same strict empty-directory policy as
// directoryIsEmpty, except for the agent-owned .etcd3_api breadcrumb. The
// marker is written before execing etcd and is not etcd state; treating it as
// preserved state prevents an otherwise fresh node from ever retrying a safe
// bootstrap after an unsuccessful etcd launch.
func etcdDataDirectoryIsFresh(path string) bool {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() != ".etcd3_api" || !entry.Type().IsRegular() {
			return false
		}
	}
	return true
}

// identityProbeToken authenticates the read-only peer probe without exposing
// the replication password itself. The endpoint still returns no secrets, but
// requiring a shared HMAC prevents arbitrary Internet clients from inventorying
// cluster state on the public proxy port.
func identityProbeToken(cfg *config.Config) string {
	mac := hmac.New(sha256.New, []byte(cfg.PostgresReplicationPassword))
	_, _ = mac.Write([]byte(cfg.AppName + "\x00" + cfg.PatroniScope))
	return hex.EncodeToString(mac.Sum(nil))
}

func validIdentityProbeToken(cfg *config.Config, got string) bool {
	want := identityProbeToken(cfg)
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func writeIdentityResponse(w http.ResponseWriter, cfg *config.Config, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != clusterIdentityPath {
		http.NotFound(w, r)
		return
	}
	if !validIdentityProbeToken(cfg, r.Header.Get("X-Flux-Cluster-Probe")) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	identity := localNodeIdentity(cfg)
	if identity.PlacementArmed && identity.IdentityError == "" && identity.PostgresSystemIdentifier != "" {
		if cohort, ok := readPlacementCohort(cfg, identity.PostgresSystemIdentifier); ok {
			identity.PlacementCovered = cohort.Covered
		}
	}
	if r.Header.Get("X-Flux-Join-Probe") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), joinProofTimeout)
		identity.Join = localReplacementProof(ctx, cfg, identity)
		cancel()
	}
	body, err := json.Marshal(identity)
	if err != nil {
		http.Error(w, "identity unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("X-Flux-Identity-Signature", identityResponseSignature(cfg, r.Header.Get("X-Flux-Probe-Nonce"), body))
	_, _ = w.Write(body)
}

func probePeerIdentity(ctx context.Context, cfg *config.Config, ip string) (nodeIdentity, error) {
	return probePeerIdentityWithJoin(ctx, cfg, ip, false)
}

func probePeerIdentityWithJoin(ctx context.Context, cfg *config.Config, ip string, join bool) (nodeIdentity, error) {
	url := fmt.Sprintf("http://%s:%d%s", ip, cfg.HostProxyPort, clusterIdentityPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nodeIdentity{}, err
	}
	req.Header.Set("X-Flux-Cluster-Probe", identityProbeToken(cfg))
	if join {
		req.Header.Set("X-Flux-Join-Probe", "1")
	}
	var nonceBytes [32]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return nodeIdentity{}, err
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	req.Header.Set("X-Flux-Probe-Nonce", nonce)
	timeout := time.Duration(cfg.BootstrapPeerProbeTimeout) * time.Second
	if join {
		timeout = max(timeout, joinProofTimeout+time.Second)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nodeIdentity{}, fmt.Errorf("identity endpoint status %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nodeIdentity{}, err
		}
		want := identityResponseSignature(cfg, nonce, body)
		if !hmac.Equal([]byte(want), []byte(resp.Header.Get("X-Flux-Identity-Signature"))) {
			return nodeIdentity{}, fmt.Errorf("unauthenticated identity response")
		}
		var identity nodeIdentity
		if err := json.Unmarshal(body, &identity); err != nil {
			return nodeIdentity{}, err
		}
		return identity, nil
	}

	// Compatibility/safety fallback for a peer still running an older image:
	// Patroni can prove that PGDATA is non-empty, which is sufficient to block a
	// fresh bootstrap. It can never provide positive "empty" evidence.
	pc := patroni.New(cfg.SSLEnabled, cfg.HostPatroniAPIPort)
	defer pc.Close()
	patroniCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.BootstrapPeerProbeTimeout)*time.Second)
	defer cancel()
	info, patroniErr := pc.GetInfo(patroniCtx, ip)
	if patroniErr == nil && info != nil && info.DatabaseSystemIdentifier != "" {
		return nodeIdentity{
			AppName:                  cfg.AppName,
			PatroniScope:             cfg.PatroniScope,
			NodeName:                 nodeNameFromIP(ip),
			PGDataEmpty:              false,
			PostgresSystemIdentifier: info.DatabaseSystemIdentifier,
			// Unknown is intentionally represented as non-empty. This result is
			// evidence to refuse initdb, never evidence to permit it.
			EtcdDataEmpty:  false,
			MembershipView: nil,
		}, nil
	}
	return nodeIdentity{}, fmt.Errorf("identity probe failed: %w", err)
}

func probeAllPeerIdentities(ctx context.Context, cfg *config.Config, ips []string) []peerIdentityResult {
	results := make([]peerIdentityResult, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(i int, ip string) {
			defer wg.Done()
			identity, err := probePeerIdentity(ctx, cfg, ip)
			results[i] = peerIdentityResult{IP: ip, Identity: identity, Err: err}
		}(i, ip)
	}
	wg.Wait()
	return results
}

// evaluateFreshPeerEvidence is pure so the safety policy can be exhaustively
// unit tested. Bootstrap requires positive, unanimous evidence: every expected
// peer must answer, identify the same app/scope and membership view, and report
// both PGDATA and etcd as empty.
func evaluateFreshPeerEvidence(cfg *config.Config, results []peerIdentityResult) (bool, string) {
	expectedPeers := len(otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName))
	if len(results) != expectedPeers {
		return false, fmt.Sprintf("received %d peer results, expected %d", len(results), expectedPeers)
	}
	expectedView := membershipNames(cfg.EtcdInitialCluster)
	seen := make(map[string]bool)
	for _, result := range results {
		if seen[result.IP] || !containsString(otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName), result.IP) {
			return false, "duplicate or unexpected peer evidence"
		}
		seen[result.IP] = true
		if result.Err != nil {
			return false, fmt.Sprintf("peer %s unreachable or ambiguous: %v", result.IP, result.Err)
		}
		identity := result.Identity
		if identity.BootstrapProtocol != 1 {
			return false, fmt.Sprintf("peer %s must be upgraded before automatic bootstrap", result.IP)
		}
		if !identity.BootstrapEtcdEmpty || identity.RememberedSystemID != "" {
			return false, fmt.Sprintf("peer %s retains etcd state or a database identity", result.IP)
		}
		if identity.IdentityError != "" {
			return false, identity.IdentityError
		}
		if identity.AppName != cfg.AppName || identity.PatroniScope != cfg.PatroniScope {
			return false, fmt.Sprintf("peer %s belongs to app/scope %q/%q", result.IP, identity.AppName, identity.PatroniScope)
		}
		expectedName := nodeNameFromIP(result.IP)
		if identity.NodeName != expectedName {
			return false, fmt.Sprintf("peer %s identifies as %q, expected %q", result.IP, identity.NodeName, expectedName)
		}
		if !identity.PGDataEmpty || identity.PostgresSystemIdentifier != "" || identity.PostgresListening {
			return false, fmt.Sprintf("peer %s has PostgreSQL data (system_id=%s)", result.IP, identity.PostgresSystemIdentifier)
		}
		if !identity.EtcdDataEmpty {
			return false, fmt.Sprintf("peer %s has existing etcd data", result.IP)
		}
		if !equalStrings(identity.MembershipView, expectedView) {
			return false, fmt.Sprintf("peer %s has membership view %v, expected %v", result.IP, identity.MembershipView, expectedView)
		}
	}
	return true, "all expected peers explicitly confirmed empty state"
}

// evaluateRecoveryAuthority permits automatic dead-cluster recovery only when
// every expected node provides authenticated, mutually consistent evidence.
// A single PGDATA-bearing node remains authoritative for restore workflows. If
// multiple copies exist after total DCS loss, they must share one system ID and
// every etcd directory must be empty. A unique durable primary is preferred;
// if it was permanently lost, replicas must share one timeline and the most
// advanced durable WAL position wins (with deterministic ordering for ties).
// Any ambiguity blocks creation of a new epoch.
func evaluateRecoveryAuthority(cfg *config.Config, local nodeIdentity, results []peerIdentityResult) (recoveryAuthority, bool, string) {
	expectedPeers := len(otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName))
	if len(results) != expectedPeers {
		return recoveryAuthority{}, false, fmt.Sprintf("received %d peer results, expected %d", len(results), expectedPeers)
	}

	expectedView := membershipNames(cfg.EtcdInitialCluster)
	all := []peerIdentityResult{{IP: cfg.MyIP, Identity: local}}
	all = append(all, results...)
	var dataNodes []peerIdentityResult
	allEtcdEmpty := true

	for _, result := range all {
		if result.Err != nil {
			return recoveryAuthority{}, false, fmt.Sprintf("peer %s unreachable or ambiguous: %v", result.IP, result.Err)
		}
		identity := result.Identity
		if identity.IdentityError != "" {
			return recoveryAuthority{}, false, identity.IdentityError
		}
		if identity.AppName != cfg.AppName || identity.PatroniScope != cfg.PatroniScope {
			return recoveryAuthority{}, false, fmt.Sprintf("node %s belongs to app/scope %q/%q", result.IP, identity.AppName, identity.PatroniScope)
		}
		expectedName := nodeNameFromIP(result.IP)
		if identity.NodeName != expectedName {
			return recoveryAuthority{}, false, fmt.Sprintf("node %s identifies as %q, expected %q", result.IP, identity.NodeName, expectedName)
		}
		if !equalStrings(identity.MembershipView, expectedView) {
			return recoveryAuthority{}, false, fmt.Sprintf("node %s has membership view %v, expected %v", result.IP, identity.MembershipView, expectedView)
		}
		if !identity.EtcdDataEmpty {
			allEtcdEmpty = false
		}
		if identity.PGDataEmpty {
			if identity.PostgresSystemIdentifier != "" || identity.PostgresDurableRole != "" ||
				identity.PostgresTimeline != 0 || identity.PostgresWALPosition != "" {
				return recoveryAuthority{}, false, fmt.Sprintf(
					"node %s reports empty PGDATA with PostgreSQL identity metadata", result.IP)
			}
			continue
		}
		if identity.PostgresSystemIdentifier == "" {
			return recoveryAuthority{}, false, fmt.Sprintf("node %s has PostgreSQL data but its system ID is unreadable", result.IP)
		}
		if cfg.ExpectedSystemID != "" && identity.PostgresSystemIdentifier != cfg.ExpectedSystemID {
			return recoveryAuthority{}, false, "recovery data differs from pinned PostgreSQL identity"
		}
		dataNodes = append(dataNodes, result)
	}

	if len(dataNodes) == 0 {
		return recoveryAuthority{}, false, "no PostgreSQL data-bearing node found"
	}
	if len(dataNodes) == 1 {
		identity := dataNodes[0].Identity
		authority := recoveryAuthority{IP: dataNodes[0].IP, NodeName: identity.NodeName, SystemID: identity.PostgresSystemIdentifier}
		return authority, true, fmt.Sprintf("all expected nodes confirmed %s as the sole PostgreSQL authority", authority.NodeName)
	}

	if !allEtcdEmpty {
		return recoveryAuthority{}, false, fmt.Sprintf(
			"%d PostgreSQL copies exist but at least one node retains etcd state", len(dataNodes))
	}

	systemID := dataNodes[0].Identity.PostgresSystemIdentifier
	var primary *peerIdentityResult
	var replicas []peerIdentityResult
	for i := range dataNodes {
		node := &dataNodes[i]
		identity := node.Identity
		if identity.PostgresSystemIdentifier != systemID {
			return recoveryAuthority{}, false, fmt.Sprintf(
				"PostgreSQL system IDs disagree: node %s has %s, expected %s",
				node.IP, identity.PostgresSystemIdentifier, systemID)
		}
		switch identity.PostgresDurableRole {
		case "primary":
			if primary != nil {
				return recoveryAuthority{}, false, fmt.Sprintf(
					"multiple durable primary candidates: %s and %s", primary.IP, node.IP)
			}
			primary = node
		case "replica":
			replicas = append(replicas, *node)
		default:
			return recoveryAuthority{}, false, fmt.Sprintf(
				"node %s has PostgreSQL data but durable role %q is ambiguous", node.IP, identity.PostgresDurableRole)
		}
	}
	if primary == nil {
		selected, position, reason, ok := selectMostAdvancedReplica(replicas)
		if !ok {
			return recoveryAuthority{}, false, reason
		}
		authority := recoveryAuthority{
			IP:       selected.IP,
			NodeName: selected.Identity.NodeName,
			SystemID: systemID,
		}
		return authority, true, fmt.Sprintf(
			"former primary is absent; all expected nodes selected %s as the most advanced surviving replica at timeline %d LSN %s",
			authority.NodeName, position.Timeline, formatPostgresLSN(position.LSN))
	}
	authority := recoveryAuthority{
		IP:       primary.IP,
		NodeName: primary.Identity.NodeName,
		SystemID: systemID,
	}
	return authority, true, fmt.Sprintf(
		"all expected nodes confirmed total DCS loss and %s as the unique durable PostgreSQL primary",
		authority.NodeName)
}

func selectMostAdvancedReplica(replicas []peerIdentityResult) (peerIdentityResult, postgresRecoveryPosition, string, bool) {
	if len(replicas) == 0 {
		return peerIdentityResult{}, postgresRecoveryPosition{},
			"multiple PostgreSQL copies exist but no durable primary or replica candidate was found", false
	}
	var selected peerIdentityResult
	var best postgresRecoveryPosition
	for _, replica := range replicas {
		identity := replica.Identity
		lsn, err := parsePostgresLSN(identity.PostgresWALPosition)
		if err != nil || identity.PostgresTimeline == 0 || lsn == 0 {
			return peerIdentityResult{}, postgresRecoveryPosition{}, fmt.Sprintf(
				"replica %s has no readable durable WAL position", replica.IP), false
		}
		position := postgresRecoveryPosition{Timeline: identity.PostgresTimeline, LSN: lsn}
		if best.Timeline != 0 && position.Timeline != best.Timeline {
			return peerIdentityResult{}, postgresRecoveryPosition{}, fmt.Sprintf(
				"replica timelines disagree: node %s has timeline %d, expected %d",
				replica.IP, position.Timeline, best.Timeline), false
		}
		if best.Timeline == 0 || position.LSN > best.LSN ||
			(position.LSN == best.LSN && identity.NodeName < selected.Identity.NodeName) {
			selected = replica
			best = position
		}
	}
	return selected, best, "", true
}

func discoverRecoveryAuthority(cfg *config.Config) (recoveryAuthority, bool, string) {
	id, err := expectedSystemID(cfg)
	if err != nil {
		return recoveryAuthority{}, false, err.Error()
	}
	recoveryCfg := *cfg
	recoveryCfg.ExpectedSystemID = id
	cfg = &recoveryCfg
	// Retirement is an operator's assertion of fencing. Any live response from
	// a retired address contradicts that assertion and blocks rebuilding DCS.
	retired := unionIPs(splitCSV(cfg.RetiredClusterIPs))
	if len(retired) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		results := probeAllPeerIdentities(ctx, cfg, retired)
		cancel()
		for _, result := range results {
			if result.Err == nil {
				return recoveryAuthority{}, false, "retired member is still reachable: " + result.IP
			}
		}
	}
	otherIPs := otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName)
	timeout := time.Duration(cfg.BootstrapPeerProbeTimeout) * time.Second
	if timeout < time.Second {
		timeout = time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Second)
	results := probeAllPeerIdentities(ctx, cfg, otherIPs)
	cancel()
	return evaluateRecoveryAuthority(cfg, localNodeIdentity(cfg), results)
}

// confirmRecoveryAuthorityWithPeers requires the same unique authority across
// repeated probes. This prevents a single transient view during Flux churn
// from authorizing a new etcd epoch.
func confirmRecoveryAuthorityWithPeers(cfg *config.Config) (recoveryAuthority, bool, string) {
	cycles := cfg.BootstrapPeerConfirmCycles
	if cycles < 1 {
		cycles = 1
	}
	interval := time.Duration(cfg.BootstrapPeerProbeInterval) * time.Second
	if interval < time.Second {
		interval = time.Second
	}

	var confirmed recoveryAuthority
	for cycle := 1; cycle <= cycles; cycle++ {
		authority, ok, reason := discoverRecoveryAuthority(cfg)
		if !ok {
			var placementReason string
			authority, ok, placementReason = discoverPlacementRecovery(cfg)
			if ok {
				pkglog.Infof("%s", placementReason)
			} else {
				reason += "; automatic retirement: " + placementReason
			}
		}
		if !ok {
			return recoveryAuthority{}, false, reason
		}
		if cycle > 1 && authority != confirmed {
			return recoveryAuthority{}, false, fmt.Sprintf(
				"recovery authority changed between probes: %#v != %#v", confirmed, authority)
		}
		confirmed = authority
		pkglog.Infof("recovery authority confirmation %d/%d: %s (%s)",
			cycle, cycles, authority.NodeName, authority.SystemID)
		if cycle < cycles {
			time.Sleep(interval)
		}
	}
	return confirmed, true, fmt.Sprintf(
		"all expected nodes repeatedly confirmed %s as the PostgreSQL recovery authority", confirmed.NodeName)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func confirmFreshClusterWithPeers(cfg *config.Config) bool {
	otherIPs := otherIPsFromInitialCluster(cfg.EtcdInitialCluster, cfg.MyName)
	api := fluxapi.New(cfg.FluxAPIURL)
	cycles := cfg.BootstrapPeerConfirmCycles
	if cycles < 1 {
		cycles = 1
	}
	interval := time.Duration(cfg.BootstrapPeerProbeInterval) * time.Second
	if interval < time.Second {
		interval = time.Second
	}

	confirmed := 0
	for confirmed < cycles {
		// Do not infer completeness from the current gossip/location response.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		count, err := api.InstanceCount(ctx, cfg.AppName)
		var ips []string
		if err == nil {
			ips, err = api.ListIPs(ctx, cfg.AppName)
		}
		cancel()
		view := unionIPs(ips)
		var names []string
		for _, ip := range view {
			names = append(names, nodeNameFromIP(ip))
		}
		sort.Strings(names)
		if err != nil || count != len(view) || !containsString(view, cfg.MyIP) ||
			!equalStrings(names, membershipNames(cfg.EtcdInitialCluster)) {
			pkglog.Errorf("AUTOMATIC BOOTSTRAP BLOCKED: incomplete or changing deployment (expected=%d discovered=%d error=%v)", count, len(view), err)
			return false
		}
		local := localNodeIdentity(cfg)
		if !local.PGDataEmpty || local.PostgresListening || !etcdDataDirectoryIsFresh("/var/lib/etcd") ||
			local.IdentityError != "" || local.RememberedSystemID != "" {
			pkglog.Errorf("AUTOMATIC BOOTSTRAP BLOCKED: local data or database identity survives")
			return false
		}
		ctx, cancel = context.WithTimeout(context.Background(),
			time.Duration(cfg.BootstrapPeerProbeTimeout+1)*time.Second)
		results := probeAllPeerIdentities(ctx, cfg, otherIPs)
		cancel()
		ok, reason := evaluateFreshPeerEvidence(cfg, results)
		if !ok {
			pkglog.Errorf("FRESH BOOTSTRAP BLOCKED: %s", reason)
			return false
		}
		confirmed++
		pkglog.Infof("fresh-state peer confirmation %d/%d: %s", confirmed, cycles, reason)
		if confirmed < cycles {
			time.Sleep(interval)
		}
	}
	return true
}

func identityResponseSignature(cfg *config.Config, nonce string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(cfg.PostgresReplicationPassword))
	digest := sha256.Sum256(body)
	_, _ = mac.Write([]byte("flux-identity-v1\x00" + cfg.AppName + "\x00" + cfg.PatroniScope + "\x00" + nonce + "\x00"))
	_, _ = mac.Write(digest[:])
	return hex.EncodeToString(mac.Sum(nil))
}
