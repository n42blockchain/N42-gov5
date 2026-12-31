// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// Entry-point plumbing for the n42 CLI application.
// Wires the urfave/cli App lifecycle around conf.Config: opens the
// DB, constructs internal/node.Node, starts pprof / signal
// handlers and blocks on SIGINT / SIGTERM for graceful shutdown.
// Also loads keystore accounts and performs start-up sanity logging.

package main

import (
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/accounts"
	"github.com/n42blockchain/N42/accounts/keystore"
	"github.com/n42blockchain/N42/cmd/utils"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

func appRun(ctx *cli.Context) error {
	// The parser stops at the first word that is no command: the flags after
	// it would be ignored and the node would start on the default chain.
	if word := ctx.Args().First(); word != "" {
		return fmt.Errorf("unknown command %q: nothing was started; the node itself starts with flags alone, see n42 --help", word)
	}
	keepGivenPoolLimits(ctx, &DefaultConfig.TxPoolCfg)
	if len(cfgFile) > 0 {
		if err := loadConfigOverFlags(ctx, cfgFile, &DefaultConfig); err != nil {
			return err
		}
	} else {
		DefaultConfig.NetworkCfg.ListenersAddress = listenAddress.Value()
		DefaultConfig.NetworkCfg.BootstrapPeers = bootstraps.Value()
		if len(privateKey) > 0 {
			DefaultConfig.NetworkCfg.LocalPeerKey = privateKey
		}

		DefaultConfig.P2PCfg.StaticPeers = p2pStaticPeers.Value()
		DefaultConfig.P2PCfg.BootstrapNodeAddr = p2pBootstrapNode.Value()
		DefaultConfig.P2PCfg.DenyListCIDR = p2pDenyList.Value()
		DefaultConfig.P2PCfg.DataDir = DefaultConfig.NodeCfg.DataDir

		// Only applied in flag-driven mode (no --config file): a config file is
		// treated as fully explicit, same precedent as the P2P overrides above.
		// A bool zero-value cannot distinguish "config file said false" from
		// "never mentioned it", so auto-enabling under a config file would risk
		// silently overriding an explicit `enabled: false`.
		applyN42NativeProductionDefaults(ctx)
	}

	if err := conf.ValidateAndApplyDefaults(&DefaultConfig); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	// Before anything in the data directory is created or changed.
	if err := refuseLowDisk(DefaultConfig.NodeCfg.DataDir, minFreeDiskBytes(ctx), getFreeDiskSpace, os.Stderr); err != nil {
		return err
	}

	log.Init(DefaultConfig.NodeCfg, DefaultConfig.LoggerCfg)
	mdbx.SetWriteProbeLogger(log.Info)

	if err := applySecretKeyFlags(ctx, &DefaultConfig); err != nil {
		return err
	}

	releasePID, err := acquirePIDFile(DefaultConfig.NodeCfg.DataDir, os.Getpid())
	if err != nil {
		return err
	}
	defer func() {
		if err := releasePID(); err != nil {
			log.Warn("failed to remove PID file", "err", err)
		}
	}()

	if DefaultConfig.PprofCfg.Pprof {
		if DefaultConfig.PprofCfg.MaxCpu > 0 {
			runtime.GOMAXPROCS(DefaultConfig.PprofCfg.MaxCpu)
		}
		if DefaultConfig.PprofCfg.TraceMutex {
			f := DefaultConfig.PprofCfg.MutexProfileFraction()
			runtime.SetMutexProfileFraction(f)
			log.Info("mutex profiling enabled", "fraction", f)
		}
		if DefaultConfig.PprofCfg.TraceBlock {
			r := DefaultConfig.PprofCfg.BlockProfileRate()
			runtime.SetBlockProfileRate(r)
			log.Info("block profiling enabled", "rate_ns", r)
		}

		pprofServer := &http.Server{
			Addr:    fmt.Sprintf("127.0.0.1:%d", DefaultConfig.PprofCfg.Port),
			Handler: nil,
		}
		go func() {
			if err := pprofServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("failed to setup go pprof", "err", err)
			}
		}()
		defer pprofServer.Close()
	}

	// S14 (docs/QS_BLOCK_TIME_BUDGET.md 6cb-6ce): contention profiling for the
	// ~450ms of an in-tenure cycle's 520ms consensus vote round-trip that no
	// named wait accounts for. Independent of PprofCfg.TraceMutex/TraceBlock
	// (the qs harness does not set those) so one env switch turns on both
	// this and the hotstuff vote-path stamps (internal/consensus/hotstuff).
	// Must run before node.NewNode starts the consensus service, so nothing
	// contended at startup goes unprofiled. Off by default: no profiling
	// overhead unless a round opts in. /debug/pprof/mutex and /debug/pprof/block
	// are already served wherever pprof is (net/http/pprof's blank import
	// above registers them unconditionally; they report empty until the
	// rates below are set).
	if os.Getenv("N42_CONTENTION_DIAG") == "1" {
		runtime.SetMutexProfileFraction(5)
		runtime.SetBlockProfileRate(1_000_000)
		log.Info("contention profiling enabled (N42_CONTENTION_DIAG=1)", "mutexFraction", 5, "blockProfileRateNs", 1_000_000)
	}

	stack, err := node.NewNode(ctx, &DefaultConfig)
	if err != nil {
		log.PrintErrorBox("Node Startup Failed", []string{err.Error()})
		return err
	}

	StartNode(ctx, stack, false)

	// Unlock any account specifically requested
	unlockAccounts(ctx, stack, &DefaultConfig)

	// Register wallet event handlers to open and auto-derive wallets
	events := make(chan accounts.WalletEvent, 16)
	sub := stack.AccountManager().Subscribe(events)
	defer sub.Unsubscribe()

	go func() {
		// Open any wallets already attached
		for _, wallet := range stack.AccountManager().Wallets() {
			if err := wallet.Open(""); err != nil {
				log.Warn("Failed to open wallet", "url", wallet.URL(), "err", err)
			}
		}
		// Listen for wallet event till termination
		for event := range events {
			switch event.Kind {
			case accounts.WalletArrived:
				if err := event.Wallet.Open(""); err != nil {
					log.Warn("New wallet appeared, failed to open", "url", event.Wallet.URL(), "err", err)
				}
			case accounts.WalletOpened:
				status, _ := event.Wallet.Status()
				log.Info("New wallet appeared", "url", event.Wallet.URL(), "status", status)

				var derivationPaths []accounts.DerivationPath
				if event.Wallet.URL().Scheme == "ledger" {
					derivationPaths = append(derivationPaths, accounts.LegacyLedgerBaseDerivationPath)
				}
				derivationPaths = append(derivationPaths, accounts.DefaultBaseDerivationPath)

				event.Wallet.SelfDerive(derivationPaths, nil)

			case accounts.WalletDropped:
				log.Info("Old wallet dropped", "url", event.Wallet.URL())
				event.Wallet.Close()
			}
		}
	}()

	stack.Wait()

	return nil
}

// applyN42NativeProductionDefaults flips mobileverify and coprocessor from
// opt-in to opt-out for the n42 native chain profile — production n42
// deployments should carry both by default; eth-el deployments are untouched
// (mobile attestation is an n42-native feature and must not activate there,
// see docs/mobile-attestation-design.md; coprocessor default-enable is scoped
// the same way for consistency and because it has never been exercised on an
// eth-el node). Only takes effect when the operator did not pass the flag
// explicitly (ctx.IsSet), so --mobileverify=false / --coprocessor=false still
// win. Coprocessor's non-Enabled fields are filled from
// DefaultCoprocessorCfg() when this flips it on, mirroring the equivalent
// fill ApplyDefaults already does for MobileVerifyCfg.
func applyN42NativeProductionDefaults(ctx *cli.Context) {
	profile, err := params.ResolveExecutionProfile(DefaultConfig.NodeCfg.Profile)
	if err != nil || profile.IsEthereumEL() {
		return
	}
	if !ctx.IsSet("mobileverify") {
		DefaultConfig.MobileVerifyCfg.Enabled = true
	}
	if !ctx.IsSet("coprocessor") {
		DefaultConfig.CoprocessorCfg.Enabled = true
	}
	if DefaultConfig.CoprocessorCfg.Enabled {
		d := conf.DefaultCoprocessorCfg()
		if DefaultConfig.CoprocessorCfg.MaxConcurrentTasks == 0 {
			DefaultConfig.CoprocessorCfg.MaxConcurrentTasks = d.MaxConcurrentTasks
		}
		if DefaultConfig.CoprocessorCfg.TaskTimeoutSec == 0 {
			DefaultConfig.CoprocessorCfg.TaskTimeoutSec = d.TaskTimeoutSec
		}
		if DefaultConfig.CoprocessorCfg.MaxPendingTasks == 0 {
			DefaultConfig.CoprocessorCfg.MaxPendingTasks = d.MaxPendingTasks
		}
		if DefaultConfig.CoprocessorCfg.PruneIntervalSec == 0 {
			DefaultConfig.CoprocessorCfg.PruneIntervalSec = d.PruneIntervalSec
		}
		if DefaultConfig.CoprocessorCfg.OptimisticChallengeSec == 0 {
			DefaultConfig.CoprocessorCfg.OptimisticChallengeSec = d.OptimisticChallengeSec
		}
		if DefaultConfig.CoprocessorCfg.OptimisticBondWei == 0 {
			DefaultConfig.CoprocessorCfg.OptimisticBondWei = d.OptimisticBondWei
		}
		if DefaultConfig.CoprocessorCfg.MinProviderStake == 0 {
			DefaultConfig.CoprocessorCfg.MinProviderStake = d.MinProviderStake
		}
		if DefaultConfig.CoprocessorCfg.SlashPercentage == 0 {
			DefaultConfig.CoprocessorCfg.SlashPercentage = d.SlashPercentage
		}
	}
}

// unlockAccounts unlocks any account specifically requested.
func unlockAccounts(ctx *cli.Context, stack *node.Node, cfg *conf.Config) {
	var unlocks []string
	inputs := strings.Split(ctx.String(UnlockedAccountFlag.Name), ",")
	for _, input := range inputs {
		if trimmed := strings.TrimSpace(input); trimmed != "" {
			unlocks = append(unlocks, trimmed)
		}
	}

	// Short circuit if there is no account to unlock.
	if len(unlocks) == 0 {
		return
	}
	// If insecure account unlocking is not allowed if node's APIs are exposed to external.
	// Print warning log to user and skip unlocking.
	if !cfg.NodeCfg.InsecureUnlockAllowed && cfg.NodeCfg.ExtRPCEnabled() {
		utils.Fatalf("Account unlock with HTTP access is forbidden!")
	}
	// Security: check if keystore backend is available before accessing
	backends := stack.AccountManager().Backends(keystore.KeyStoreType)
	if len(backends) == 0 {
		utils.Fatalf("No keystore backend available for unlocking accounts")
	}
	ks := backends[0].(*keystore.KeyStore)
	passwords := MakePasswordList(ctx)
	for i, account := range unlocks {
		unlockAccount(ks, account, i, passwords)
	}
}

// MakePasswordList reads password lines from the file specified by the global --password flag.
func MakePasswordList(ctx *cli.Context) []string {
	path := ctx.Path(PasswordFileFlag.Name)
	if path == "" {
		return nil
	}
	text, err := os.ReadFile(path)
	if err != nil {
		log.Error("Failed to read password ", "file", err)
		return nil
	}
	lines := strings.Split(string(text), "\n")
	// Sanitise DOS line endings.
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines
}

func StartNode(ctx *cli.Context, stack *node.Node, isConsole bool) {
	// The guard runs from before the services start; a stop it decides on
	// during the start is carried out once the start has returned.
	diskStop := startDiskGuard(ctx, stack)
	if err := stack.Start(); err != nil {
		log.Critf("Error starting protocol stack: %v", err)
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("panic in signal handler goroutine: %v", r)
				func() {
					defer func() { recover() }()
					stack.Close()
				}()
			}
		}()

		sigc := make(chan os.Signal, 1)
		signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigc)

		shutdown := func(sig os.Signal) {
			// Print beautiful shutdown banner
			log.PrintShutdownBanner()

			// Create a done channel to track completion
			done := make(chan struct{})

			go func() {
				defer func() {
					if r := recover(); r != nil {
						log.Errorf("panic during shutdown: %v", r)
					}
					close(done)
				}()
				stack.Close()
			}()

			// Wait for shutdown with timeout, allow force quit
			forceQuitCount := 3
			ticker := time.NewTicker(1 * time.Second)
			defer ticker.Stop()

			timeout := time.After(30 * time.Second)
			elapsed := 0

			for {
				select {
				case <-done:
					log.PrintShutdownComplete()
					return

				case <-timeout:
					log.PrintError("Shutdown timeout (30s), forcing exit...")
					os.Exit(1)

				case <-ticker.C:
					elapsed++
					if elapsed%5 == 0 {
						log.PrintWarning(fmt.Sprintf("Still shutting down... (%ds)", elapsed))
					}

				case <-sigc:
					forceQuitCount--
					if forceQuitCount <= 0 {
						log.PrintError("Force quit requested, exiting immediately!")
						os.Exit(1)
					}
					log.PrintWarning(fmt.Sprintf("Press Ctrl+C %d more time(s) to force quit", forceQuitCount))
				}
			}
		}

		shutdown(awaitStop(sigc, diskStop, isConsole))
	}()
}

// awaitStop waits for what ends the node: a signal of the operator, or the disk
// guard. An operator's signal ends it also while the guard holds the node up.
func awaitStop(sigc <-chan os.Signal, diskStop <-chan struct{}, isConsole bool) os.Signal {
	for {
		select {
		case sig := <-sigc:
			// In JS console mode SIGINT is the console's; SIGTERM still stops.
			if !isConsole || sig == syscall.SIGTERM {
				return sig
			}
		case <-diskStop:
			return syscall.SIGTERM
		}
	}
}

// minFreeDiskBytes is the disk limit of --data.minfreedisk, 0 when off.
func minFreeDiskBytes(ctx *cli.Context) uint64 {
	if gb := ctx.Int(MinFreeDiskSpaceFlag.Name); ctx.IsSet(MinFreeDiskSpaceFlag.Name) && gb > 0 {
		return uint64(min(gb, 1<<30)) << 30
	}
	return 0
}

// startDiskGuard starts the disk guard, if it is on, and returns the channel it
// closes when the node has to stop; nil when off.
func startDiskGuard(ctx *cli.Context, stack *node.Node) <-chan struct{} {
	limit := minFreeDiskBytes(ctx)
	if limit == 0 {
		if stack.SigningValidator() {
			log.Warn("The disk guard is off: this validator does not stop when its disk runs low (--data.minfreedisk)")
		}
		return nil
	}
	g := newDiskGuard(stack.InstanceDir(), limit)
	if g.dir == "" {
		return nil
	}
	stopped := make(chan struct{})
	g.latch, g.evidenceUnwritten = stack.LatchSigningForDisk, stack.ForkEvidenceUnwritten
	g.height, g.view = stack.ConsensusHeight, stack.ConsensusView
	g.teardown = func() { close(stopped) }
	if err := g.prepare(os.Getpid()); err != nil {
		log.Error("Failed to prepare the stop reason file, a stop will not write it", "err", err)
	}
	go g.run(nil)
	return stopped
}
