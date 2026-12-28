package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RunOnFlux/flux-pg-cluster/internal/config"
	"github.com/RunOnFlux/flux-pg-cluster/internal/etcdmgr"
	"github.com/RunOnFlux/flux-pg-cluster/internal/patroni"
)

const replacementIdentityFile = "/var/lib/etcd/.flux-pg-identity.json"

var errUnknownIdentity = errors.New("no known PostgreSQL cluster identity")
var errConflictingReplacement = errors.New("conflicting replacement identity evidence")

// The signed response itself can require four seconds of local verification.
// Leave time for the caller's linearizable DCS reads and network round trip.
const joinProofTimeout = 4 * time.Second

// This proof is only added to nonce-signed join responses after a live local
// database and linearizable DCS reads agree. It never authorizes initdb.
type replacementProof struct {
	SystemID string `json:"system_id"`
	DCSID    string `json:"dcs_id"`
	Leader   string `json:"leader"`
}

func restoreReplacementIdentity(cfg *config.Config, path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var h clusterHistory
	if err := json.Unmarshal(b, &h); err != nil {
		return fmt.Errorf("replacement history: %w", err)
	}
	if h.Version != 1 || h.App != cfg.AppName || h.Scope != cfg.PatroniScope || !validSystemID(h.SystemID) {
		return errors.New("replacement history belongs to an invalid or different cluster")
	}
	if cfg.ExpectedSystemID != "" && cfg.ExpectedSystemID != h.SystemID {
		return errors.New("deployment identity conflicts with remembered replacement identity")
	}
	cfg.ExpectedSystemID = h.SystemID
	cfg.ClusterSeedIPs = strings.Join(unionIPs(splitCSV(cfg.ClusterSeedIPs), h.Members), ",")
	return nil
}

func saveReplacementIdentity(cfg *config.Config, dataDir, path, id string, peers []string) error {
	if !directoryIsEmpty(dataDir) || !validSystemID(id) {
		return errors.New("only a strictly empty replacement may learn a valid identity")
	}
	copyCfg := *cfg
	if err := restoreReplacementIdentity(&copyCfg, path); err != nil {
		return err
	}
	if copyCfg.ExpectedSystemID != "" && copyCfg.ExpectedSystemID != id {
		return errors.New("refusing to replace an existing cluster identity")
	}
	h := clusterHistory{Version: 1, App: cfg.AppName, Scope: cfg.PatroniScope, SystemID: id, Members: peers}
	b, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWrite(path, b); err != nil {
		return err
	}
	cfg.ExpectedSystemID = id
	return nil
}

// Get uses etcd's default linearizable consistency, so a member without quorum
// cannot supply the initialization/leader proof even if member list is cached.
func readReplacementDCS(ctx context.Context, cfg *config.Config, ec *etcdmgr.Client) (replacementProof, error) {
	var p replacementProof
	prefix := "/patroni/" + cfg.PatroniScope
	var err error
	if p.SystemID, err = ec.Get(ctx, prefix+"/initialize"); err != nil {
		return p, err
	}
	if p.Leader, err = ec.Get(ctx, prefix+"/leader"); err != nil {
		return p, err
	}
	if p.DCSID, err = ec.ClusterID(ctx); err != nil {
		return p, err
	}
	if !validSystemID(p.SystemID) || p.Leader == "" || p.DCSID == "" {
		return p, errors.New("DCS has no initialized cluster with a leader")
	}
	members, err := ec.MemberList(ctx)
	if err != nil {
		return p, err
	}
	leader := etcdmgr.FindByName(members, p.Leader)
	if leader == nil || leader.IsLearner || leader.Unstarted {
		return p, errors.New("DCS leader is not a registered voting member")
	}
	return p, nil
}

func localReplacementProof(ctx context.Context, cfg *config.Config, identity nodeIdentity) *replacementProof {
	if identity.IdentityError != "" || !validSystemID(identity.PostgresSystemIdentifier) {
		return nil
	}
	ec := etcdmgr.New(fmt.Sprintf("%s://127.0.0.1:%d", cfg.EtcdProtocol(), cfg.EtcdClientPort), etcdSSLOpts(cfg))
	p, err := readReplacementDCS(ctx, cfg, ec)
	if err != nil || p.SystemID != identity.PostgresSystemIdentifier {
		return nil
	}
	pc := patroni.New(cfg.SSLEnabled, cfg.PatroniAPIPort)
	defer pc.Close()
	info, err := pc.GetInfo(ctx, "127.0.0.1")
	if err != nil || !runningReplacementDatabase(info, p.SystemID) {
		return nil
	}
	return &p
}

func runningReplacementDatabase(info *patroni.NodeInfo, id string) bool {
	return info != nil && info.DatabaseSystemIdentifier == id &&
		(info.State == "running" || info.State == "streaming") &&
		(info.Role == "primary" || info.Role == "master" || info.Role == "replica")
}

// Older images do not sign identity responses. Only certificate-verified HTTPS
// may authenticate their live database; the ordinary curl-k polling client is
// deliberately not used as positive trust evidence here.
func legacyReplacementInfo(ctx context.Context, cfg *config.Config, ip string) (*patroni.NodeInfo, error) {
	return legacyReplacementInfoAt(ctx, cfg, ip, "/etc/ssl/cluster/ca/ca.crt")
}

func legacyReplacementInfoAt(ctx context.Context, cfg *config.Config, ip, caPath string) (*patroni.NodeInfo, error) {
	if !cfg.SSLEnabled {
		return nil, errors.New("legacy peer without TLS cannot authenticate a replacement identity")
	}
	ca, err := os.ReadFile(caPath)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid cluster CA")
	}
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 2 * time.Second,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+net.JoinHostPort(ip, fmt.Sprint(cfg.HostPatroniAPIPort))+"/patroni", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("legacy Patroni status %d", resp.StatusCode)
	}
	var info patroni.NodeInfo
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info)
	return &info, err
}

func replacementEvidence(ctx context.Context, cfg *config.Config, ip string, ec *etcdmgr.Client) (replacementProof, error) {
	p, err := readReplacementDCS(ctx, cfg, ec)
	if err != nil {
		return p, fmt.Errorf("read replacement DCS: %w", err)
	}
	identity, probeErr := probePeerIdentityWithJoin(ctx, cfg, ip, true)
	if probeErr == nil {
		if identity.AppName != cfg.AppName || identity.PatroniScope != cfg.PatroniScope ||
			identity.NodeName != nodeNameFromIP(ip) || identity.IdentityError != "" ||
			(identity.PostgresSystemIdentifier != "" && identity.PostgresSystemIdentifier != p.SystemID) ||
			(identity.PGDataEmpty && identity.PostgresSystemIdentifier != "") {
			return p, errConflictingReplacement
		}
		if identity.PGDataEmpty || identity.PostgresSystemIdentifier == "" {
			return p, errors.New("peer has not restored its database yet")
		}
		if identity.Join != nil {
			if *identity.Join != p {
				return p, errConflictingReplacement
			}
			return p, nil
		}
	}
	if probeErr == nil {
		probeErr = errors.New("signed response lacks a live join proof")
	}
	info, err := legacyReplacementInfo(ctx, cfg, ip)
	if err != nil {
		return p, fmt.Errorf("identity probe: %w; verified Patroni fallback: %w", probeErr, err)
	}
	if !runningReplacementDatabase(info, p.SystemID) {
		return p, errConflictingReplacement
	}
	return p, nil
}

func agreeReplacementEvidence(proofs []replacementProof) (replacementProof, error) {
	if len(proofs) == 0 {
		return replacementProof{}, errors.New("no authenticated healthy initialized peer")
	}
	first := proofs[0]
	if !validSystemID(first.SystemID) || first.DCSID == "" || first.Leader == "" {
		return replacementProof{}, errors.New("incomplete replacement proof")
	}
	for _, p := range proofs[1:] {
		if p != first {
			return replacementProof{}, errConflictingReplacement
		}
	}
	return first, nil
}

func learnReplacementIdentity(ctx context.Context, cfg *config.Config, seed *etcdmgr.Client) (string, error) {
	if cfg.PostgresReplicationPassword == "" || !directoryIsEmpty(postgresDataDir) {
		return "", errors.New("identity learning requires cluster credentials and empty PGDATA")
	}
	u, err := url.Parse(seed.Endpoint)
	if err != nil || net.ParseIP(u.Hostname()) == nil {
		return "", errors.New("invalid replacement seed")
	}
	seedIP := u.Hostname()
	ips := unionIPs(candidateIPs(cfg), []string{seedIP})
	probeOrder := []string{seedIP}
	for _, ip := range ips {
		if ip != seedIP && ip != cfg.MyIP {
			probeOrder = append(probeOrder, ip)
		}
	}
	if seedIP == cfg.MyIP {
		return "", errors.New("cannot learn replacement identity from self")
	}
	p, err := collectReplacementEvidence(ctx, probeOrder, func(ctx context.Context, ip string) (replacementProof, error) {
		endpoint := cfg.EtcdProtocol() + "://" + net.JoinHostPort(ip, fmt.Sprint(cfg.HostEtcdClientPort))
		return probeReplacementEvidence(ctx, cfg, ip, etcdmgr.New(endpoint, etcdSSLOpts(cfg)))
	})
	if err != nil {
		return "", err
	}
	current, err := readReplacementDCS(ctx, cfg, seed)
	if err != nil || current != p {
		return "", errors.New("replacement authority changed during verification")
	}
	if err := saveReplacementIdentity(cfg, postgresDataDir, replacementIdentityFile, p.SystemID, ips); err != nil {
		return "", err
	}
	// Patroni starts as postgres and cannot traverse etcd's private directory.
	// Publish the learned value in the existing runtime config before joining.
	if err := cfg.WriteClusterEnv(); err != nil {
		return "", err
	}
	return p.SystemID, nil
}

// Probe the seed and historical addresses concurrently. Serial timeouts on
// removed hosts must not exhaust the deadline for the final seed recheck.
func collectReplacementEvidence(ctx context.Context, peers []string, probe func(context.Context, string) (replacementProof, error)) (replacementProof, error) {
	type result struct {
		proof replacementProof
		err   error
	}
	results := make([]result, len(peers))
	jobs := make(chan int, len(peers))
	for i := range peers {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(len(peers), 4) {
		wg.Go(func() {
			for i := range jobs {
				results[i].proof, results[i].err = probe(ctx, peers[i])
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return replacementProof{}, err
	}
	var proofs []replacementProof
	for i, r := range results {
		if r.err == nil {
			proofs = append(proofs, r.proof)
		} else if i == 0 || errors.Is(r.err, errConflictingReplacement) {
			return replacementProof{}, fmt.Errorf("peer %s failed database verification: %w", peers[i], r.err)
		}
	}
	return agreeReplacementEvidence(proofs)
}

func probeReplacementEvidence(ctx context.Context, cfg *config.Config, ip string, ec *etcdmgr.Client) (replacementProof, error) {
	probeCtx, cancel := context.WithTimeout(ctx, joinProofTimeout+4*time.Second)
	defer cancel()
	return replacementEvidence(probeCtx, cfg, ip, ec)
}

func learnedSystemID(cfg *config.Config, dataDir, path string) (string, error) {
	copyCfg := *cfg
	if err := restoreReplacementIdentity(&copyCfg, filepath.Clean(path)); err != nil {
		return "", err
	}
	return expectedSystemIDAt(&copyCfg, dataDir)
}
