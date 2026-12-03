package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RunOnFlux/flux-pg-cluster/internal/config"
	"github.com/RunOnFlux/flux-pg-cluster/internal/fluxapi"
	pkglog "github.com/RunOnFlux/flux-pg-cluster/internal/log"
)

const (
	placementProtocol      = 1 // Version 1 peers enforce a lease no longer than placementLease.
	placementLease         = 45 * time.Second
	placementPoll          = 3 * time.Second
	placementRecoveryDelay = placementLease + 2*placementPoll
	placementViewFile      = "/run/flux-pg-placement.json"
)

var (
	placementArmedFile   = filepath.Join(postgresDataDir, ".flux-agent", "placement-guard")
	placementRetiredFile = filepath.Join(postgresDataDir, ".flux-agent", "placement-retired")
)

type placementView struct {
	IPs      []string      `json:"ips"`
	Since    time.Duration `json:"since"`
	Observed time.Duration `json:"observed"`
	Armed    bool          `json:"armed"`
}

// Linux uptime includes suspend and is shared by processes in the container.
// Elapsed-time decisions must not depend on clocks agreeing between hosts.
func placementUptime() (time.Duration, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	uptime, _, _ := strings.Cut(string(data), " ")
	seconds, err := strconv.ParseFloat(uptime, 64)
	return time.Duration(seconds * float64(time.Second)), err
}

func readPlacementView() (placementView, bool) {
	var view placementView
	data, err := os.ReadFile(placementViewFile)
	if err != nil || json.Unmarshal(data, &view) != nil {
		return view, false
	}
	now, err := placementUptime()
	return view, err == nil && view.Since > 0 && view.Observed >= view.Since && view.Observed <= now &&
		now-view.Observed <= 2*placementPoll
}

func placementSource(cfg *config.Config) string {
	source := sha256.Sum256([]byte(strings.TrimRight(cfg.FluxAPIURL, "/")))
	return hex.EncodeToString(source[:])
}

// A node still listed during a rolling update may renew its existing lease.
// Enrollment, retirement and recovery require the full declared topology.
func fetchPlacementView(ctx context.Context, api *fluxapi.Client, app string) ([]string, bool) {
	ips, err := api.ListIPs(ctx, app)
	if err != nil {
		return nil, false
	}
	unique := unionIPs(ips)
	count, err := api.InstanceCount(ctx, app)
	return unique, err == nil && len(unique) == count && len(unique) == len(ips)
}

func placementMarkerExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// The container's PID 1 owns the lease. Exiting that PID terminates all
// processes in its PID namespace, including direct PostgreSQL sessions and
// detached postmasters. Supervisor alone cannot fence detached children.
func runSupervise() {
	_ = os.Remove(placementViewFile)
	armed := placementMarkerExists(placementArmedFile)
	enabled, _ := strconv.ParseBool(os.Getenv("FLUX_PLACEMENT_RECOVERY"))
	if !enabled && !armed && !placementMarkerExists(placementRetiredFile) {
		path, err := exec.LookPath("supervisord")
		if err == nil {
			err = syscall.Exec(path, []string{path, "-n"}, os.Environ())
		}
		pkglog.Fatalf("start supervisor: %v", err)
	}
	if os.Getpid() != 1 {
		pkglog.Fatalf("placement guard must run as PID 1")
	}
	cfg := config.FromEnv()
	if err := config.LoadClusterEnv(cfg); err != nil {
		pkglog.Fatalf("placement guard configuration: %v", err)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	supervisorPath, err := exec.LookPath("supervisord")
	if err != nil {
		pkglog.Fatalf("locate supervisor: %v", err)
	}
	var supervisor *os.Process
	exited := make(chan error, 1)
	var view placementView
	var eligibleUntil time.Duration
	var runningDeadline atomic.Int64
	go enforcePlacementDeadline(&runningDeadline)

	type observation struct {
		ips      []string
		at       time.Duration
		complete bool
	}
	observations := make(chan observation)
	go func() {
		api := fluxapi.New(cfg.FluxAPIURL)
		for {
			at, clockErr := placementUptime()
			ctx, cancel := context.WithTimeout(context.Background(), placementPoll)
			ips, complete := fetchPlacementView(ctx, api, cfg.AppName)
			cancel()
			if clockErr != nil {
				ips, complete = nil, false
			}
			observations <- observation{ips, at, complete}
			time.Sleep(placementPoll)
		}
	}()

	watch := time.NewTicker(250 * time.Millisecond)
	defer watch.Stop()
	for {
		select {
		case sig := <-signals:
			if supervisor != nil {
				_ = supervisor.Signal(sig)
				if err := <-exited; err != nil {
					pkglog.Fatalf("supervisor shutdown: %v", err)
				}
			}
			return
		case err := <-exited:
			pkglog.Fatalf("supervisor exited: %v", err)
		case current := <-observations:
			included := containsString(current.ips, cfg.MyIP)
			if included {
				// Do not renew a deadline that has already expired.
				if deadline := runningDeadline.Load(); deadline > 0 && current.at >= time.Duration(deadline) {
					os.Exit(1)
				}
				eligibleUntil = current.at + placementLease
				if current.complete && !armed && fileExists(filepath.Join(postgresDataDir, "global", "pg_control")) {
					if err := atomicWrite(placementArmedFile, []byte(cfg.MyIP+"\n")); err != nil {
						pkglog.Warnf("could not enroll placement guard: %v", err)
					} else {
						armed = true
						pkglog.Infof("placement guard enrolled for %s", cfg.MyIP)
					}
				}
			}
			if armed && supervisor != nil && included {
				runningDeadline.Store(int64(eligibleUntil))
			}
			if !current.complete {
				view = placementView{}
				_ = os.Remove(placementViewFile)
				break
			}
			if !equalStrings(view.IPs, current.ips) {
				view.Since = current.at
			}
			view.IPs, view.Observed = current.ips, current.at
			// Persist exclusion before the deadline. The watchdog does not
			// wait for storage if writing this marker stalls.
			if armed && !included && view.Observed-view.Since >= 2*placementPoll &&
				!placementMarkerExists(placementRetiredFile) {
				if err := atomicWrite(placementRetiredFile, []byte(cfg.MyIP+"\n")); err != nil {
					pkglog.Errorf("cannot persist placement retirement: %v", err)
				} else {
					pkglog.Warnf("PLACEMENT FENCED: %s absent from the complete Flux placement view", cfg.MyIP)
					if supervisor != nil {
						os.Exit(1)
					}
				}
			}
			view.Armed = armed
			data, err := json.Marshal(view)
			if err == nil {
				err = atomicWrite(placementViewFile, data)
			}
			if err != nil {
				_ = os.Remove(placementViewFile)
				pkglog.Warnf("could not publish placement view: %v", err)
			}
		case <-watch.C:
		}

		now, err := placementUptime()
		if supervisor == nil && !placementMarkerExists(placementRetiredFile) &&
			(!armed || (err == nil && now < eligibleUntil)) {
			if armed {
				runningDeadline.Store(int64(eligibleUntil))
			}
			supervisor, err = os.StartProcess(supervisorPath, []string{supervisorPath, "-n"}, &os.ProcAttr{
				Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
			})
			if err != nil {
				pkglog.Fatalf("start supervisor: %v", err)
			}
			go func(pid int) { exited <- reapContainerChildren(pid) }(supervisor.Pid)
		}
	}
}

// Lease enforcement does not wait on a network request, filesystem sync or
// a logging pipe. PID 1's exit closes even sessions bypassing the proxy.
func enforcePlacementDeadline(deadline *atomic.Int64) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		if until := deadline.Load(); until > 0 {
			now, err := placementUptime()
			if err != nil || now >= time.Duration(until) {
				os.Exit(1)
			}
		}
	}
}

// When running as PID 1 we also adopt PostgreSQL children that have detached
// from their launcher. Reap them while waiting for the Supervisor process.
func reapContainerChildren(supervisorPID int) error {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if pid == supervisorPID {
			if status.Exited() && status.ExitStatus() == 0 {
				return nil
			}
			return fmt.Errorf("supervisor wait status: %v", status)
		}
	}
}
