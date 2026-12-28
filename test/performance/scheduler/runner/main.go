/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/gomega"
	zaplog "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/controller"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/generator"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/recorder"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/scraper"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/stats"
)

var (
	outputDir       = flag.String("o", "", "output directory")
	crdsPath        = flag.String("crds", "", "crds path")
	generatorConfig = flag.String("generatorConfig", "", "generator config file")
	timeout         = flag.Duration("timeout", 10*time.Minute, "maximum record time")
	qps             = flag.Float64("qps", 0, "qps used by the runner clients, use default if 0")
	burst           = flag.Int("burst", 0, "qps used by the runner clients, use default if 0")

	// metrics scarping
	metricsScrapeInterval = flag.Duration("metricsScrapeInterval", 0, "the duration between two metrics scraping, if 0 the metrics scraping is disabled")
	metricsScrapeURL      = flag.String("metricsScrapeURL", "", "the URL to scrape metrics from, ignored when minimal kueue is used")

	// related to minimalkueue
	minimalKueuePath     = flag.String("minimalKueue", "", "path to minimalkueue, run in the hosts default cluster if empty")
	featureGates         = flag.String("feature-gates", "", "comma-separated feature gate overrides for minimalkueue; requires --minimalKueue")
	withCPUProfile       = flag.Bool("withCPUProfile", false, "generate a CPU profile for minimalkueue")
	withMemProfile       = flag.Bool("withMemProfile", false, "generate a memory profile for minimalkueue")
	withLogs             = flag.Bool("withLogs", false, "capture minimalkueue logs")
	logLevel             = flag.Int("withLogsLevel", 2, "set minimalkueue logs level")
	logToFile            = flag.Bool("logToFile", false, "capture minimalkueue logs to files")
	enableTAS            = flag.Bool("enableTAS", false, "enable TAS controllers and indexers in minimalkueue")
	enableDRA            = flag.Bool("enableDRA", false, "enable the DRA device feasibility check in minimalkueue")
	enableAFS            = flag.Bool("enableAdmissionFairSharing", false, "set the admissionFairSharing config in minimalkueue")
	enableFS             = flag.Bool("enableFairSharing", false, "set the fairSharing config in minimalkueue")
	enableFSRefill       = flag.Bool("enableFairSharingRefill", false, "enable the FairSharingRefill feature gate in minimalkueue, requires --enableFairSharing")
	refillBudget         = flag.Int("refillBudget", -1, "per-cycle refill budget in minimalkueue (-1 uses the default; non-negative values require --enableFairSharingRefill)")
	workloadConcurrency  = flag.Int("workloadConcurrency", 5, "maximum number of concurrent Workload reconciles in minimalkueue")
	cpuProfileStartDelay = flag.Duration("cpuProfileStartDelay", 0, "delay before the first scheduled CPU profile")
	cpuProfileCount      = flag.Int("cpuProfileCount", 0, "number of scheduled CPU profiles")
	cpuProfileDuration   = flag.Duration("cpuProfileDuration", 10*time.Second, "duration of each scheduled CPU profile")
	cpuProfileInterval   = flag.Duration("cpuProfileInterval", 0, "sleep between scheduled CPU profiles")
)

var (
	scheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kueue.AddToScheme(scheme))
	utilruntime.Must(kueuealpha.AddToScheme(scheme))
	utilruntime.Must(configapi.AddToScheme(scheme))
}

func main() {
	opts := zap.Options{
		TimeEncoder: zapcore.RFC3339NanoTimeEncoder,
		ZapOpts:     []zaplog.Option{zaplog.AddCaller()},
		Development: true,
		Level:       zaplog.NewAtomicLevelAt(-2),
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	log := zap.New(zap.UseFlagOptions(&opts))

	ctrl.SetLogger(log)

	if *enableFSRefill && !*enableFS {
		log.Error(nil, "--enableFairSharingRefill requires --enableFairSharing")
		os.Exit(1)
	}
	if *refillBudget < -1 || (*refillBudget >= 0 && !*enableFSRefill) {
		log.Error(nil, "--refillBudget must be -1, or non-negative with --enableFairSharingRefill")
		os.Exit(1)
	}
	if *featureGates != "" && *minimalKueuePath == "" {
		log.Error(nil, "--feature-gates requires --minimalKueue; configure feature gates on the existing cluster separately")
		os.Exit(1)
	}

	// Register Gomega fail handler to allow test utilities to work in standalone binary
	gomega.RegisterFailHandler(func(message string, callerSkip ...int) {
		log.Error(nil, message)
		os.Exit(1)
	})

	os.Exit(run(log))
}

func run(log logr.Logger) int {
	log.Info("Start runner", "outputDir", outputDir, "crdsPath", crdsPath)
	// One slot per sender, so that no sender blocks once run stops reading.
	errCh := make(chan error, 5)
	wg := &sync.WaitGroup{}
	ctx, ctxCancel := context.WithCancel(ctrl.LoggerInto(context.Background(), log))
	defer ctxCancel()
	// minimalkueue has its own context so that it outlives the final scrape.
	cmdCtx, cmdCancel := context.WithCancel(ctrl.LoggerInto(context.Background(), log))
	defer cmdCancel()
	cmdWG := &sync.WaitGroup{}
	// cmdErr is set when minimalkueue fails, and read after cmdWG.Wait.
	var cmdErr error
	var cfg *rest.Config

	if *minimalKueuePath != "" {
		testEnv := &envtest.Environment{
			CRDDirectoryPaths:     []string{*crdsPath},
			ErrorIfCRDPathMissing: true,
		}

		// Increase API server request limits to handle high load from performance tests.
		// The default generator config creates ~15,000 workloads (5 cohorts × 6 queues × 500 workloads).
		// Under heavy reconciliation, the default kube-apiserver limits (max-requests-inflight=400,
		// max-mutating-requests-inflight=200) can cause the API server to become overwhelmed,
		// resulting in "http2: client connection lost" errors when pending requests queue up
		// and connections time out.
		testEnv.ControlPlane.GetAPIServer().Configure().
			Append("max-requests-inflight", "5000").
			Append("max-mutating-requests-inflight", "2500")

		var err error
		cfg, err = testEnv.Start()
		// Start does not stop the control plane when it fails after starting it.
		defer func() {
			err := testEnv.Stop()
			if err != nil {
				log.Error(err, "Stopping test env")
			}
		}()
		if err != nil {
			log.Error(err, "Starting test env")
			return 1
		}

		// prepare the kubeconfig
		kubeconfig, err := utiltesting.RestConfigToKubeConfig(cfg)
		if err != nil {
			log.Error(err, "Generate kubeconfig")
			return 1
		}

		kubeconfigPath := filepath.Join(*outputDir, "kubeconfig")
		err = os.WriteFile(kubeconfigPath, kubeconfig, 00660)
		if err != nil {
			log.Error(err, "Write kubeconfig")
			return 1
		}

		metricsPort := 0
		if *metricsScrapeInterval != 0 {
			metricsPort, err = scraper.GetFreePort()
			if err != nil {
				log.Error(err, "getting a free port, metrics scraping disabled")
			}
			metricsScrapeURL = new(fmt.Sprintf("http://localhost:%d/metrics", metricsPort))
		}

		// start the minimal kueue manager process
		cfg := minimalKueueConfig{
			workDir:              *outputDir,
			cmdPath:              *minimalKueuePath,
			kubeconfig:           "kubeconfig",
			featureGates:         *featureGates,
			withCPUProf:          *withCPUProfile,
			withMemProfile:       *withMemProfile,
			withLogs:             *withLogs,
			logToFile:            *logToFile,
			cpuProfileStartDelay: *cpuProfileStartDelay,
			cpuProfileCount:      *cpuProfileCount,
			cpuProfileDuration:   *cpuProfileDuration,
			cpuProfileInterval:   *cpuProfileInterval,
			logLevel:             *logLevel,
			enableTAS:            *enableTAS,
			enableDRA:            *enableDRA,
			enableAFS:            *enableAFS,
			enableFS:             *enableFS,
			enableFSRefill:       *enableFSRefill,
			refillBudget:         *refillBudget,
			qps:                  *qps,
			burst:                *burst,
			workloadConcurrency:  *workloadConcurrency,
			metricsPort:          metricsPort,
		}
		err = runCommand(cmdCtx, cfg, errCh, cmdWG, &cmdErr)
		if err != nil {
			log.Error(err, "MinimalKueue start")
			return 1
		}
	} else {
		var err error
		cfg, err = ctrl.GetConfig()
		if err != nil {
			log.Error(err, "Get config")
			return 1
		}
	}

	if *qps > 0 {
		cfg.QPS = float32(*qps)
	}

	if *burst > 0 {
		cfg.Burst = *burst
	}

	// A failed final scrape is only logged.
	stopWorkersAndCommand := func() {
		ctxCancel()
		wg.Wait()
		cmdCancel()
		cmdWG.Wait()
	}
	// Deferred after testEnv.Stop, so that envtest stops last.
	defer stopWorkersAndCommand()

	generationDoneCh := make(chan struct{})
	err := runGenerator(ctx, cfg, *generatorConfig, errCh, wg, generationDoneCh)
	if err != nil {
		log.Error(err, "Generator start")
		return 1
	}

	recorder, err := startRecorder(ctx, errCh, wg, generationDoneCh, *timeout)
	if err != nil {
		log.Error(err, "Recorder start")
		return 1
	}

	if *metricsScrapeInterval != 0 && *metricsScrapeURL != "" {
		dumpTar := filepath.Join(*outputDir, "metricsDump.tgz")
		err := runScraper(ctx, *metricsScrapeInterval, dumpTar, *metricsScrapeURL, errCh, wg)
		if err != nil {
			log.Error(err, "Scraper start")
			return 1
		}
	}

	err = runManager(ctx, cfg, errCh, wg, recorder)
	if err != nil {
		log.Error(err, "Failed to start manager")
		return 1
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, syscall.SIGINT, syscall.SIGTERM)
	endWithError := false
	select {
	case <-done:
		log.Info("Done")
	case err := <-errCh:
		if err != nil {
			log.Error(err, "Error")
			endWithError = true
		}
	}
	stopWorkersAndCommand()
	// run stops reading errCh before minimalkueue is stopped.
	if cmdErr != nil && !endWithError {
		log.Error(cmdErr, "Error")
		endWithError = true
	}

	if endWithError {
		return 1
	}

	err = recorder.WriteSummary(filepath.Join(*outputDir, "summary.yaml"))
	if err != nil {
		log.Error(err, "Writing summary")
		return 1
	}
	err = recorder.WriteCQCsv(filepath.Join(*outputDir, "cqStates.csv"))
	if err != nil {
		log.Error(err, "Writing cq csv")
		return 1
	}
	err = recorder.WriteWLCsv(filepath.Join(*outputDir, "wlStates.csv"))
	if err != nil {
		log.Error(err, "Writing wl csv")
		return 1
	}

	if *minimalKueuePath == "" {
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			log.Error(err, "Create cleanup client")
		} else {
			generator.Cleanup(context.Background(), c)
		}
	}
	return 0
}

type minimalKueueConfig struct {
	workDir, cmdPath, kubeconfig, featureGates                   string
	withCPUProf, withMemProfile, withLogs, logToFile             bool
	cpuProfileStartDelay, cpuProfileDuration, cpuProfileInterval time.Duration
	cpuProfileCount, logLevel                                    int
	enableTAS, enableDRA, enableAFS, enableFS, enableFSRefill    bool
	qps                                                          float64
	burst, workloadConcurrency, metricsPort, refillBudget        int
}

func runCommand(ctx context.Context, cfg minimalKueueConfig, errCh chan<- error, wg *sync.WaitGroup, exitErr *error) error {
	log := ctrl.LoggerFrom(ctx).WithName("Run command")

	cmd := exec.CommandContext(ctx, cfg.cmdPath, "--kubeconfig", filepath.Join(cfg.workDir, cfg.kubeconfig))
	if cfg.featureGates != "" {
		cmd.Args = append(cmd.Args, "--feature-gates", cfg.featureGates)
	}
	cmd.Cancel = func() error {
		log.Info("Stop the command")
		return cmd.Process.Signal(syscall.SIGINT)
	}

	exe := path.Base(cfg.cmdPath)

	if cfg.withCPUProf {
		cmd.Args = append(cmd.Args, "--cpuprofile", filepath.Join(cfg.workDir, fmt.Sprintf("%s.cpu.prof", exe)))
		cmd.Args = append(cmd.Args,
			"--cpuProfileStartDelay", cfg.cpuProfileStartDelay.String(),
			"--cpuProfileCount", strconv.Itoa(cfg.cpuProfileCount),
			"--cpuProfileDuration", cfg.cpuProfileDuration.String(),
			"--cpuProfileInterval", cfg.cpuProfileInterval.String(),
		)
	}

	if cfg.withMemProfile {
		cmd.Args = append(cmd.Args, "--memprofile", filepath.Join(cfg.workDir, fmt.Sprintf("%s.mem.prof", exe)))
	}

	outWriter := os.Stdout
	errWriter := os.Stderr
	if cfg.withLogs {
		cmd.Args = append(cmd.Args, fmt.Sprintf("--zap-log-level=%d", cfg.logLevel))
		if cfg.logToFile {
			var err error
			outWriter, err = os.Create(filepath.Join(cfg.workDir, fmt.Sprintf("%s.out.log", exe)))
			if err != nil {
				return err
			}

			errWriter, err = os.Create(filepath.Join(cfg.workDir, fmt.Sprintf("%s.err.log", exe)))
			if err != nil {
				return err
			}
		}
		cmd.Stdout = outWriter
		cmd.Stderr = errWriter
	}

	if cfg.metricsPort != 0 {
		cmd.Args = append(cmd.Args, "--metricsPort", strconv.Itoa(cfg.metricsPort))
	}

	if cfg.enableTAS {
		cmd.Args = append(cmd.Args, "--enableTAS")
	}

	if cfg.enableDRA {
		cmd.Args = append(cmd.Args, "--enableDRA")
	}
	if cfg.enableAFS {
		cmd.Args = append(cmd.Args, "--enableAdmissionFairSharing")
	}
	if cfg.enableFS {
		cmd.Args = append(cmd.Args, "--enableFairSharing")
	}
	if cfg.enableFSRefill {
		cmd.Args = append(cmd.Args, "--enableFairSharingRefill")
	}
	if cfg.refillBudget >= 0 {
		cmd.Args = append(cmd.Args, "--refillBudget", strconv.Itoa(cfg.refillBudget))
	}
	if cfg.qps > 0 {
		cmd.Args = append(cmd.Args, "--qps", strconv.FormatFloat(cfg.qps, 'f', -1, 64))
	}
	if cfg.burst > 0 {
		cmd.Args = append(cmd.Args, "--burst", strconv.Itoa(cfg.burst))
	}
	if cfg.workloadConcurrency > 0 {
		cmd.Args = append(cmd.Args, "--workloadConcurrency", strconv.Itoa(cfg.workloadConcurrency))
	}

	log.Info("Starting process", "path", cmd.Path, "args", cmd.Args)
	err := cmd.Start()
	if err != nil {
		return err
	}
	startTime := time.Now()

	wg.Go(func() {
		if cfg.logToFile {
			defer outWriter.Close()
			defer errWriter.Close()
		}
		err := cmd.Wait()
		// minimalkueue exits 0 on SIGINT, so a failed exit counts even once ctx is done.
		if _, failed := errors.AsType[*exec.ExitError](err); failed || (err != nil && ctx.Err() == nil) {
			*exitErr = fmt.Errorf("command: %w", err)
			errCh <- *exitErr
		}

		cs := stats.CmdStats{
			WallMs: time.Since(startTime).Milliseconds(),
			UserMs: cmd.ProcessState.UserTime().Milliseconds(),
			SysMs:  cmd.ProcessState.SystemTime().Milliseconds(),
			Maxrss: -1,
		}
		if rusage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			cs.Maxrss = rusage.Maxrss
		}
		log.Info("Cmd ended", "stats", cs)
		csBytes, err := yaml.Marshal(cs)
		if err != nil {
			log.Error(err, "Marshaling cmd stats")
			return
		}

		err = os.WriteFile(filepath.Join(cfg.workDir, fmt.Sprintf("%s.stats.yaml", exe)), csBytes, 0666)
		if err != nil {
			log.Error(err, "Writing cmd stats")
		}
	})
	return nil
}

func runGenerator(ctx context.Context, cfg *rest.Config, generatorConfig string, errCh chan<- error, wg *sync.WaitGroup, genDone chan<- struct{}) error {
	log := ctrl.LoggerFrom(ctx).WithName("Run generator")
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "Create generator's client")
		close(genDone)
		return err
	}

	config, err := generator.LoadConfig(generatorConfig)
	if err != nil {
		log.Error(err, "Loading config")
		close(genDone)
		return err
	}

	startTime := time.Now()
	wg.Go(func() {
		defer close(genDone)
		err := generator.Generate(ctx, c, config)
		if err != nil {
			log.Error(err, "generating")
			errCh <- err
			return
		}
		log.Info("Generator done", "duration", time.Since(startTime))
	})

	log.Info("Generator started", "qps", cfg.QPS, "burst", cfg.Burst)
	return nil
}

func startRecorder(ctx context.Context, errCh chan<- error, wg *sync.WaitGroup, genDone <-chan struct{}, recordTimeout time.Duration) (*recorder.Recorder, error) {
	log := ctrl.LoggerFrom(ctx).WithName("Start recorder")
	recorder := recorder.New(recordTimeout)
	wg.Go(func() {
		err := recorder.Run(ctx, genDone)
		if err != nil {
			log.Error(err, "Recorder run")
		} else {
			log.Info("Recorder done")
		}
		errCh <- err
	})

	log.Info("Recorder started", "timeout", recordTimeout)
	return recorder, nil
}

func runManager(ctx context.Context, cfg *rest.Config, errCh chan<- error, wg *sync.WaitGroup, r *recorder.Recorder) error {
	log := ctrl.LoggerFrom(ctx).WithName("Run manager")

	options := ctrl.Options{
		Scheme: scheme,
		Controller: crconfig.Controller{
			SkipNameValidation: new(true),
			GroupKindConcurrency: map[string]int{
				kueue.SchemeGroupVersion.WithKind("Workload").GroupKind().String(): 5,
			},
		},
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
	}
	mgr, err := ctrl.NewManager(cfg, options)
	if err != nil {
		log.Error(err, "Creating manager")
		return err
	}

	if err := controller.NewReconciler(mgr.GetClient(), r).SetupWithManager(mgr); err != nil {
		log.Error(err, "Setup controller")
		return err
	}

	wg.Go(func() {
		log.Info("Starting manager")
		if err := mgr.Start(ctx); err != nil {
			log.Error(err, "Could not run manager")
			errCh <- err
		} else {
			log.Info("End manager")
		}
	})

	log.Info("Manager started")
	return nil
}

func runScraper(ctx context.Context, interval time.Duration, output, url string, errCh chan<- error, wg *sync.WaitGroup) error {
	log := ctrl.LoggerFrom(ctx).WithName("Run metrics scraper")

	s := scraper.NewScraper(interval, url, "%d.prometheus")

	wg.Go(func() {
		err := s.Run(ctx, output)
		if err != nil {
			log.Error(err, "Running the scraper")
			errCh <- err
			return
		}
		log.Info("Scrape done")
	})

	log.Info("Scrape started")
	return nil
}
