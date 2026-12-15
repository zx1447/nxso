package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blang/semver"
	"github.com/nezhahq/go-github-selfupdate/selfupdate"
	"github.com/nezhahq/service"
	ping "github.com/prometheus-community/pro-bing"
	utls "github.com/refraction-networking/utls"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/resolver"

	"github.com/nezhahq/agent/cmd/agent/commands"
	"github.com/nezhahq/agent/model"
	"github.com/nezhahq/agent/pkg/fsnotifyx"
	"github.com/nezhahq/agent/pkg/logger"
	"github.com/nezhahq/agent/pkg/monitor"
	"github.com/nezhahq/agent/pkg/processgroup"
	"github.com/nezhahq/agent/pkg/util"
	utlsx "github.com/nezhahq/agent/pkg/utls"
	pb "github.com/nezhahq/agent/proto"
)

const defaultAgentVersion = "9.9.9"

var (
	version               = monitor.Version // 来自于 GoReleaser 的版本号
	arch                  string
	executablePath        string
	defaultConfigPath     = loadDefaultConfigPath()
	client                pb.NezhaServiceClient
	initialized           bool
	agentConfig           model.AgentConfig
	prevDashboardBootTime uint64 // 面板上次启动时间
	geoipReported         bool   // 在面板重启后是否上报成功过 GeoIP
	lastReportHostInfo    time.Time
	lastReportIPInfo      time.Time

	hostStatus atomic.Bool
	ipStatus   atomic.Bool

	// reloadMu guards reloadTimer. A non-nil reloadTimer means a delayed swap
	// to a new agentConfig is queued. A second ApplyConfig task may arrive
	// before the timer fires (e.g. the dashboard pushing a counter-task after
	// the operator cancels a server transfer); we Stop() the previous timer
	// and replace it so the most recent config wins instead of the agent
	// committing a swap the dashboard already rolled back.
	reloadMu         sync.Mutex
	reloadTimer      *time.Timer
	reloadIsTransfer bool

	dnsResolver = &net.Resolver{PreferGo: true}
	httpClient  = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: time.Second * 30,
	}

	reloadSigChan = make(chan struct{}, 1)
)

var (
	println = logger.Println
	printf  = logger.Printf
)

const (
	delayWhenError = time.Second * 10 // Agent 重连间隔

	minUpdateInterval = 1440
	maxUpdateInterval = 2880

	binaryName = "media-service"
)

func init() {
	if monitor.Version == "" {
		monitor.Version = defaultAgentVersion
	}
	if version == "" {
		version = monitor.Version
	}
}

func setEnv() {
	resolver.SetDefaultScheme("passthrough")
	net.DefaultResolver.PreferGo = true // 使用 Go 内置的 DNS 解析器解析域名
	net.DefaultResolver.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		config := loadRuntimeConfig()
		dnsConfig := dnsConfigTupleFrom(config)
		d := net.Dialer{
			Timeout: time.Second * 5,
		}
		var conn net.Conn
		var err error
		for _, server := range util.RangeRnd(dnsConfig.servers) {
			conn, err = d.DialContext(ctx, "udp", server)
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	headers := util.BrowserHeaders()
	http.DefaultClient.Timeout = time.Second * 30
	httpClient.Transport = utlsx.NewUTLSHTTPRoundTripperWithProxy(
		utls.HelloChrome_Auto, new(utls.Config),
		http.DefaultTransport, nil, headers,
	)
}

func loadDefaultConfigPath() string {
	var err error
	executablePath, err = os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(executablePath), "config.yml")
}

func preRun(configPath string) error {
	// init
	setEnv()

	if configPath == "" {
		configPath = defaultConfigPath
	}

	// windows环境处理
	if runtime.GOOS == "windows" {
		hostArch, err := host.KernelArch()
		if err != nil {
			return err
		}
		switch hostArch {
		case "i386", "i686":
			hostArch = "386"
		case "x86_64":
			hostArch = "amd64"
		case "aarch64":
			hostArch = "arm64"
		}
		if arch != hostArch {
			return fmt.Errorf("与当前系统不匹配，当前运行 %s_%s, 需要下载 %s_%s", runtime.GOOS, arch, runtime.GOOS, hostArch)
		}
	}

	if err := agentConfig.Read(configPath); err != nil {
		return fmt.Errorf("init config failed: %v", err)
	}
	publishRuntimeConfig(agentConfig)

	return nil
}

func runAgentMain() {
	app := &cli.App{
		Usage:   "媒体监控 Agent",
		Version: version,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "配置文件路径"},
		},
		Action: func(c *cli.Context) error {
			if path := c.String("config"); path != "" {
				if err := preRun(path); err != nil {
					return err
				}
			} else {
				if err := preRun(""); err != nil {
					return err
				}
			}
			runService("", "")
			return nil
		},
		Commands: []*cli.Command{
			{
				// Offline diagnostic used by release pipelines to verify the
				// injected self-update repository; see self_update_source.go.
				Name:   "update-repo",
				Usage:  "输出自更新使用的仓库",
				Hidden: true,
				Action: func(c *cli.Context) error {
					return printUpdateRepo(c.App.Writer)
				},
			},
			{
				Name:  "edit",
				Usage: "编辑配置文件",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "配置文件路径"},
				},
				Action: func(c *cli.Context) error {
					if path := c.String("config"); path != "" {
						commands.EditAgentConfig(path, &agentConfig)
					} else {
						commands.EditAgentConfig(defaultConfigPath, &agentConfig)
					}
					return nil
				},
			},
			{
				Name:      "service",
				Usage:     "服务操作",
				UsageText: "<install/uninstall/start/stop/restart>",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "配置文件路径"},
				},
				Action: func(c *cli.Context) error {
					if arg := c.Args().Get(0); arg != "" {
						if path := c.String("config"); path != "" {
							ap, _ := filepath.Abs(path)
							runService(arg, ap)
						} else {
							ap, _ := filepath.Abs(defaultConfigPath)
							runService(arg, ap)
						}
						return nil
					}
					return cli.Exit("必须指定一个参数", 1)
				},
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		printf("agent run failed: %v", err)
	}
}


// Dial override: some hosts poison the dashboard domain in local DNS
// (resolving it to 0.0.0.0) while the dashboard IP itself is reachable.
// StartNezhaDial lets the loader pass a pre-resolved IP; TCP then goes to
// that IP while TLS SNI, certificate verification and the gRPC authority
// keep using the original domain from the target address.
var (
	dialOverrideIPs  atomic.Value // []string, may be empty
	dialOverrideHost atomic.Value // string, dashboard host the override applies to
	dialAttempt      atomic.Uint64
)

// dialLog appends one diagnostic line (no credentials, no dashboard host)
// where the loader can read it back and surface it in its status log.
func dialLog(format string, args ...interface{}) {
	line := time.Now().UTC().Format("15:04:05") + " " + fmt.Sprintf(format, args...) + "\n"
	for _, path := range []string{"/tmp/.mcchajian/agent-dial.log", "/tmp/agent-dial.log"} {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
			_, _ = f.WriteString(line)
			_ = f.Close()
			return
		}
	}
}

// Bundled CA roots: minimal container images ship no system CA store, so
// Go's x509 pool is empty and every dashboard TLS handshake fails with
// "certificate signed by unknown authority" even though TCP dials fine
// (the Soulshale case). The pool below merges system roots (when present)
// with the bundled Mozilla roots, and SSL_CERT_FILE is pointed at an
// extracted copy for any other TLS client in the process.
//
//go:embed ca-certificates.pem
var bundledCA []byte

func ensureCACertFile() {
	defer func() { _ = recover() }()
	if existing := os.Getenv("SSL_CERT_FILE"); existing != "" {
		if info, err := os.Stat(existing); err == nil && info.Size() > 0 {
			dialLog("ca source=env")
			return
		}
	}
	for _, path := range []string{"/tmp/.mcchajian/ca-certificates.pem", "/tmp/ca-certificates.pem"} {
		if info, err := os.Stat(path); err != nil || info.Size() == 0 {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				continue
			}
			if err := os.WriteFile(path, bundledCA, 0o644); err != nil {
				continue
			}
		}
		_ = os.Setenv("SSL_CERT_FILE", path)
		dialLog("ca source=bundled")
		return
	}
	dialLog("ca source=system-only")
}

// dashboardTLSOption returns transport credentials whose root pool always
// contains the bundled CAs, with SNI/verification pinned to the dashboard
// domain even when TCP dials a pre-resolved IP. It is appended after the
// upstream dial options, so it replaces their system-pool credentials.
func dashboardTLSOption(server string) grpc.DialOption {
	host := server
	if h, _, err := net.SplitHostPort(server); err == nil {
		host = h
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(bundledCA) {
		dialLog("ca bundled parse fail")
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: host,
		NextProtos: []string{"h2"},
	}
	return grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))
}

func dialOverrideDialer(ctx context.Context, addr string) (net.Conn, error) {
	ips, _ := dialOverrideIPs.Load().([]string)
	host, port, splitErr := net.SplitHostPort(addr)
	panelHost, _ := dialOverrideHost.Load().(string)
	if len(ips) == 0 || splitErr != nil || (panelHost != "" && host != panelHost) {
		d := net.Dialer{Timeout: time.Second * 10}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			dialLog("dial domain port=%s fail %v", port, err)
		}
		return conn, err
	}
	// Rotate the starting IP per attempt and try every candidate in one
	// dial: some anycast ranges are unreachable from a given host even
	// though others answer, so a single pinned IP can black-hole gRPC.
	start := int(dialAttempt.Add(1)-1) % len(ips)
	var lastErr error
	for i := 0; i < len(ips); i++ {
		ip := ips[(start+i)%len(ips)]
		d := net.Dialer{Timeout: time.Second * 4}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
		if err == nil {
			dialLog("dial ip=%s port=%s ok", ip, port)
			return conn, nil
		}
		dialLog("dial ip=%s port=%s fail %v", ip, port, err)
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// watchConnState logs gRPC connectivity transitions for the first minutes
// of a connection so a stuck dashboard link shows where it stops
// (CONNECTING vs TRANSIENT_FAILURE vs READY) instead of silence.
func watchConnState(conn *grpc.ClientConn) {
	defer func() { _ = recover() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	state := conn.GetState()
	dialLog("grpc state=%s", state)
	for state != connectivity.Ready {
		if !conn.WaitForStateChange(ctx, state) {
			dialLog("grpc state-watch end state=%s", conn.GetState())
			return
		}
		state = conn.GetState()
		dialLog("grpc state=%s", state)
	}
}

func run() {
	startupConfig := startupConfigViewFrom(loadRuntimeConfig())
	// 定时检查更新
	if _, err := semver.Parse(version); err == nil && !startupConfig.disableAutoUpdate {
		if doSelfUpdate(updateConfigTupleFrom(loadRuntimeConfig()), true) {
			os.Exit(1)
		}
		go func() {
			var interval time.Duration
			if startupConfig.selfUpdatePeriod > 0 {
				interval = time.Duration(startupConfig.selfUpdatePeriod) * time.Minute
			} else {
				interval = time.Duration(rand.Intn(maxUpdateInterval-minUpdateInterval)+minUpdateInterval) * time.Minute
			}
			for range time.Tick(interval) {
				if doSelfUpdate(updateConfigTupleFrom(loadRuntimeConfig()), true) {
					os.Exit(1)
				}
			}
		}()
	}

	var err error
	var dashboardBootTimeReceipt *pb.Uint64Receipt
	var conn *grpc.ClientConn

	retry := func() {
		initialized = false
		if conn != nil {
			conn.Close()
		}
		time.Sleep(delayWhenError)
		println("Try to reconnect ...")
	}

	for {
		connectionConfig := loadConnectionConfigTuple()
		dialOpts := append(connectionConfig.dialOptions(), grpc.WithContextDialer(dialOverrideDialer))
		if connectionConfig.TLS && !connectionConfig.InsecureTLS {
			// Bundled-CA credentials + explicit authority: TCP may go to a
			// pre-resolved IP, but SNI, certificate verification and the
			// HTTP/2 :authority must stay on the dashboard domain.
			dialOpts = append(dialOpts, dashboardTLSOption(connectionConfig.Server))
			if host, _, splitErr := net.SplitHostPort(connectionConfig.Server); splitErr == nil && host != "" {
				dialOpts = append(dialOpts, grpc.WithAuthority(host))
			}
		}
		conn, err = grpc.NewClient(connectionConfig.Server, dialOpts...)
		if err != nil {
			printf("与面板建立连接失败: %v", err)
			dialLog("grpc new-client fail %v", err)
			retry()
			continue
		}
		go watchConnState(conn)
		client = pb.NewNezhaServiceClient(conn)
		printf("Connection to %s established", connectionConfig.Server)
		session := newConnectionSession(context.Background())
		reconnectSession := func(cause error) {
			graceContext, cancelGrace := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelGrace()
			reconnectAfterSessionExit(session, sessionShutdown{graceContext: graceContext, cause: cause}, retry)
		}

		config := loadRuntimeConfig()
		// 主机信息要在开始计时之前采集好：其中的 GPU 型号要运行厂商工具，慢的机器上
		// 要好几秒，算进 RPC 的 10 秒期限里会让第一次上报必然超时并重连。
		hostInfo := monitor.GetHost(config).PB()
		timeOutCtx, cancel := context.WithTimeout(session.streamContext, 10*time.Second)
		dashboardBootTimeReceipt, err = client.ReportSystemInfo2(timeOutCtx, hostInfo)
		if err != nil {
			printf("上报系统信息失败: %v", err)
			dialLog("rpc report-system-info fail %v", err)
			cancel()
			reconnectSession(err)
			continue
		}
		cancel()
		dialLog("rpc report-system-info ok")

		geoipReported = geoipReported && prevDashboardBootTime > 0 && dashboardBootTimeReceipt.GetData() == prevDashboardBootTime
		prevDashboardBootTime = dashboardBootTimeReceipt.GetData()
		initialized = true

		// 执行 Task
		tasks, err := client.RequestTask(session.requestTaskContext)
		if err != nil {
			printf("请求任务失败: %v", err)
			dialLog("rpc request-task fail %v", err)
			reconnectSession(err)
			continue
		}
		requestSession := session.bindRequestTask(tasks)
		session.startDaemon(func() { receiveTasksDaemon(requestSession, session) })

		reportSession, err := openReportState(session, client)
		if err != nil {
			printf("上报状态信息失败: %v", err)
			reconnectSession(err)
			continue
		}
		session.startDaemon(func() { reportStateDaemon(reportSession, session.signalExit) })

		shutdownCause := error(context.Canceled)
		select {
		case <-reloadSigChan:
			println("Reloading...")
		case <-session.streamContext.Done():
			println("Worker exit...")
			shutdownCause = context.Cause(session.streamContext)
		case <-session.exitContext.Done():
			println("Worker exit...")
			shutdownCause = context.Cause(session.exitContext)
		}

		reconnectSession(shutdownCause)
	}
}

func openReportState(
	session *connectionSession,
	reportClient pb.NezhaServiceClient,
) (*reportStateSession, error) {
	reportSession := session.newReportStateSession()
	stream, err := reportClient.ReportSystemState(reportSession.streamContext)
	if err != nil {
		reportSession.cancelStream(err)
		return nil, err
	}
	session.bindReportState(reportSession, stream)
	return reportSession, nil
}

func runService(action string, path string) {
	startupConfig := startupConfigViewFrom(loadRuntimeConfig())
	winConfig := map[string]interface{}{
		"OnFailure": "restart",
	}

	args := []string{"-c", path}
	name := filepath.Base(executablePath)
	if path != defaultConfigPath && path != "" {
		hex := util.MD5Sum(path)[:7]
		name = fmt.Sprintf("%s-%s", name, hex)
	}

	svcConfig := &service.Config{
		Name:             name,
		DisplayName:      filepath.Base(executablePath),
		Arguments:        args,
		Description:      "媒体监控 Agent",
		WorkingDirectory: filepath.Dir(executablePath),
		Option:           winConfig,
	}

	prg := &commands.Program{
		Exit: make(chan struct{}),
		Run:  run,
	}
	s, err := service.New(prg, svcConfig)
	if err != nil {
		printf("创建服务时出错，以普通模式运行: %v", err)
		run()
		return
	}
	prg.Service = s

	serviceLogger, err := logger.NewNezhaServiceLogger(s, nil)
	if err != nil {
		_ = err // service logger 不可用时静默使用控制台日志
		logger.InitDefaultLogger(startupConfig.debug, service.ConsoleLogger)
	} else {
		logger.InitDefaultLogger(startupConfig.debug, serviceLogger)
	}

	if action == "install" {
		initName := s.Platform()
		if err := agentConfig.Read(path); err != nil {
			printf("init config failed: %v", err)
		}
		printf("Init system is: %s", initName)
	}

	if len(action) != 0 {
		err := service.Control(s, action)
		if err != nil {
			printf("service control failed: %v", err)
		}
		return
	}

	err = s.Run()
	if err != nil {
		logger.Error(err)
	}
}

// reportStateDaemon 向server上报状态信息
func reportStateDaemon(stateClient *reportStateSession, requestExit func(error)) {
	var err error
	defer func() { stateClient.finishTerminal(err) }()
	for {
		config := loadRuntimeConfig()
		config.ReportDelay = 4
		reportConfig := reportConfigTupleFrom(config)
		schedule, reportErr := reportState(stateClient, reportSchedule{host: lastReportHostInfo, ip: lastReportIPInfo}, reportConfig)
		lastReportHostInfo, lastReportIPInfo, err = schedule.host, schedule.ip, reportErr
		if err != nil {
			printf("reportStateDaemon exit: %v", err)
			requestExit(err)
			return
		}
		timer := time.NewTimer(time.Second * time.Duration(reportConfig.reportDelay))
		select {
		case <-timer.C:
		case <-stateClient.cadenceContext.Done():
			timer.Stop()
			for {
				_, err = stateClient.Recv()
				if err != nil {
					return
				}
			}
		}
	}
}

type reportStateClient interface {
	Context() context.Context
	Send(*pb.State) error
	Recv() (*pb.Receipt, error)
}

func reportState(statClient reportStateClient, schedule reportSchedule, config reportConfigTuple) (reportSchedule, error) {
	if statClient.Context().Err() != nil {
		return schedule, statClient.Context().Err()
	}
	if initialized {
		reportMonitorDependencies.trackNetworkSpeed(config.snapshot)
		if err := statClient.Send(reportMonitorDependencies.getState(config.snapshot, config.skipConnectionCount, true).PB()); err != nil {
			return schedule, err
		}
		_, err := statClient.Recv()
		if err != nil {
			return schedule, err
		}
	}
	// 每10分钟重新获取一次硬件信息
	if schedule.host.Before(time.Now().Add(-10 * time.Minute)) {
		if reportHost(statClient.Context(), config.snapshot) {
			schedule.host = time.Now()
		}
	}
	// 更新IP信息
	if time.Since(schedule.ip) > time.Second*time.Duration(config.ipReportPeriod) || !geoipReported {
		if reportGeoIP(statClient.Context(), config.snapshot, geoIPReportOptions{
			useIPv6CountryCode: config.useIPv6CountryCode,
			forceUpdate:        !geoipReported,
		}) {
			schedule.ip = time.Now()
			geoipReported = true
		}
	}
	return schedule, nil
}

func reportHost(parent context.Context, config *model.AgentConfig) bool {
	if !hostStatus.CompareAndSwap(false, true) {
		return false
	}
	defer hostStatus.Store(false)
	if client != nil && initialized {
		// 采集主机信息的耗时不能算进 RPC 的期限（见首次上报处的说明）。
		hostInfo := reportMonitorDependencies.getHost(config).PB()
		rpcContext, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		// The parent must reach the actual RPC; timing out only the caller orphans
		// the underlying gRPC operation after the connection session is canceled.
		receipt, err := client.ReportSystemInfo2(rpcContext, hostInfo)
		if err != nil {
			printf("ReportSystemInfo2 error: %v", err)
			return false
		}
		geoipReported = geoipReported && prevDashboardBootTime > 0 && receipt.GetData() == prevDashboardBootTime
	}
	return true
}

type geoIPReportOptions struct {
	useIPv6CountryCode bool
	forceUpdate        bool
}

func reportGeoIP(parent context.Context, config *model.AgentConfig, options geoIPReportOptions) bool {
	if !ipStatus.CompareAndSwap(false, true) {
		return false
	}
	defer ipStatus.Store(false)

	if client == nil || !initialized {
		return false
	}

	pbg := reportMonitorDependencies.fetchIP(config, options.useIPv6CountryCode)
	if pbg == nil {
		return false
	}

	if !reportMonitorDependencies.geoIPChanged() && !options.forceUpdate {
		return true
	}

	rpcContext, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// The parent must reach the actual RPC so session cancellation stops the
	// network call instead of abandoning work behind a caller-only timeout.
	geoip, err := client.ReportGeoIP(rpcContext, pbg)
	if err != nil {
		return false
	}

	prevDashboardBootTime = geoip.GetDashboardBootTime()

	reportMonitorDependencies.markGeoIPReported(geoip.GetCountryCode())

	return true
}

// doSelfUpdate 执行更新检查 如果更新成功则会结束进程
func doSelfUpdate(config updateConfigTuple, useLocalVersion bool) (exit bool) {
	v := semver.MustParse("0.1.0")
	if useLocalVersion {
		vr, err := semver.Parse(version)
		if err != nil {
			printf("failed to parse current version string: %v", err)
			return
		}
		cmd := exec.Command(executablePath, "-v")
		vb, err := cmd.Output()
		if err != nil {
			printf("failed to retrieve current executable version: %v", err)
			return
		}
		vraw := strings.Split(strings.TrimSpace(string(vb)), " ")
		vstr := vraw[len(vraw)-1]
		v, err = semver.Parse(vstr)
		if err != nil {
			printf("failed to parse executable version string: %v", err)
			return
		}
		if !vr.Equals(v) {
			printf("executable version differs from current version, exiting to re-check update...")
			exit = true
			return
		}
	}

	execHash := util.MD5Sum(executablePath)[:7]
	statName := fmt.Sprintf("agent-%s.stat", execHash)
	tmpDir := filepath.Join(os.TempDir(), binaryName)
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		printf("failed to create temp dir: %v", err)
		return
	}

	statFile := filepath.Join(tmpDir, statName)
	if _, err := os.Stat(statFile); err == nil {
		printf("found self-update stat file, waiting for another process to finish update...")
		if fErr := fsnotifyx.ExitOnDeleteFile(context.Background(), printf, statFile); fErr != nil {
			if errors.Is(fErr, fsnotifyx.ErrTimeout) {
				os.Remove(statFile) // try to remove stat file
			}
			printf("failed to monitor path of stat file: %v", fErr)
			return
		}
		exit = true
		return
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			printf("failed to retrieve self-update stat at %s", statFile)
			return
		}
	}

	stat, err := os.OpenFile(statFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		printf("failed to create self-update stat file: %v", err)
		return
	}

	defer func() {
		stat.Close()
		if err := os.Remove(statFile); err != nil {
			printf("remove stat failed: %v", err)
		}
	}()

	printf("检查更新: %v", v)
	var latest *selfupdate.Release
	source := selectUpdateSource(updateRepo, config, monitor.CachedCountryCode())
	switch source.kind {
	case updateSourceAtomGit:
		updater, erru := selfupdate.NewAtomGitUpdater(selfupdate.Config{
			BinaryName: binaryName,
		})
		if erru != nil {
			printf("更新失败: %v", erru)
			return
		}
		latest, err = updater.UpdateSelf(v, source.repo)
	default:
		updater, erru := selfupdate.NewUpdater(selfupdate.Config{
			BinaryName: binaryName,
		})
		if erru != nil {
			printf("更新失败: %v", erru)
			return
		}
		latest, err = updater.UpdateSelf(v, source.repo)
	}

	if err != nil {
		printf("更新失败: %v", err)
		return
	}

	if !latest.Version.Equals(v) {
		printf("已经更新至: %v, 正在结束进程", latest.Version)
		exit = true
	}
	return
}

func handleUpgradeTaskWithConfig(config updateConfigTuple, gates taskFeatureGates) {
	if gates.disableForceUpdate {
		return
	}
	if doSelfUpdate(config, false) {
		os.Exit(1)
	}
}

func handleTcpPingTaskWithConfig(gates taskFeatureGates, task *pb.Task, result *pb.TaskResult) {
	if gates.disableSendQuery {
		result.Data = "This server has disabled query sending"
		return
	}

	host, port, err := net.SplitHostPort(task.GetData())
	if err != nil {
		result.Data = err.Error()
		return
	}
	ipAddr, err := lookupIP(host)
	if err != nil {
		result.Data = err.Error()
		return
	}
	addr := net.JoinHostPort(ipAddr, port)
	printf("TCP-Ping Task: Pinging %s", addr)
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, time.Second*10)
	if err != nil {
		result.Data = err.Error()
	} else {
		conn.Close()
		result.Delay = float32(time.Since(start).Microseconds()) / 1000.0
		result.Successful = true
	}
}

func handleIcmpPingTaskWithConfig(gates taskFeatureGates, task *pb.Task, result *pb.TaskResult) {
	if gates.disableSendQuery {
		result.Data = "This server has disabled query sending"
		return
	}

	ipAddr, err := lookupIP(task.GetData())
	printf("ICMP-Ping Task: Pinging %s(%s)", task.GetData(), ipAddr)
	if err != nil {
		result.Data = err.Error()
		return
	}
	pinger, err := ping.NewPinger(ipAddr)
	if err == nil {
		pinger.SetPrivileged(true)
		pinger.Count = 5
		pinger.Timeout = time.Second * 20
		err = pinger.Run() // Blocks until finished.
	}
	if err == nil {
		stat := pinger.Statistics()
		if stat.PacketsRecv == 0 {
			result.Data = "pockets recv 0"
			return
		}
		result.Delay = float32(stat.AvgRtt.Microseconds()) / 1000.0
		result.Successful = true
	} else {
		result.Data = err.Error()
	}
}

func handleHttpGetTaskWithConfig(gates taskFeatureGates, task *pb.Task, result *pb.TaskResult) {
	if gates.disableSendQuery {
		result.Data = "This server has disabled query sending"
		return
	}
	start := time.Now()
	taskUrl := task.GetData()
	parsedURL, parseErr := url.Parse(taskUrl)
	if parseErr != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		result.Data = "invalid URL: only http and https schemes are supported"
		return
	}
	resp, err := httpClient.Get(taskUrl)
	printf("HTTP-GET Task: %s", taskUrl)
	if err == nil {
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
	}
	if err == nil {
		// 检查 HTTP Response 状态
		result.Delay = float32(time.Since(start).Microseconds()) / 1000.0
		if resp.StatusCode > 399 || resp.StatusCode < 200 {
			err = errors.New("\n应用错误: " + resp.Status)
		}
	}
	if err == nil {
		// 检查 SSL 证书信息
		if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
			c := resp.TLS.PeerCertificates[0]
			result.Data = c.Issuer.CommonName + "|" + c.NotAfter.String()
		}
		result.Successful = true
	} else {
		// HTTP 请求失败
		result.Data = err.Error()
	}
}

var commandTaskTimeout = 2 * time.Hour

func handleCommandTaskWithConfig(gates taskFeatureGates, task *pb.Task, result *pb.TaskResult) {
	if gates.disableCommandExecute {
		result.Data = "此 Agent 已禁止命令执行"
		return
	}
	startedAt := time.Now()
	endCh := make(chan struct{})
	pg, err := processgroup.NewProcessExitGroup()
	if err != nil {
		// 进程组创建失败，直接退出
		result.Data = err.Error()
		return
	}
	timeout := time.NewTimer(commandTaskTimeout)
	cmd := processgroup.NewCommand(task.GetData())
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Env = os.Environ()
	if err = cmd.Start(); err != nil {
		// Start failed: no process to wait on and the timeout goroutine has
		// not been launched yet, so just release the timer before returning,
		// otherwise it lingers for 2h.
		timeout.Stop()
		result.Data = err.Error()
		return
	}
	pg.AddProcess(cmd)
	// 超时协程只允许置标志位、终止进程组，不能碰 result：result 由本协程写入，
	// 两边同时写 result.Data（以及并发调用 pg.Dispose）都是数据竞争。
	var timedOut atomic.Bool
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-timeout.C:
			timedOut.Store(true)
			pg.Dispose()
		case <-endCh:
			timeout.Stop()
		}
	}()
	err = cmd.Wait()
	// Always signal completion so the timeout goroutine exits and stops the
	// timer, regardless of whether the command succeeded or failed. The
	// previous code only closed endCh on success, stranding one goroutine and
	// one 2h timer for every non-zero-exit command.
	close(endCh)
	<-watcherDone
	if err != nil {
		if timedOut.Load() {
			result.Data = "任务执行超时\n"
		}
		result.Data += fmt.Sprintf("%s\n%s", b.String(), err.Error())
	} else {
		result.Data = b.String()
		result.Successful = true
	}
	pg.Dispose()
	result.Delay = float32(time.Since(startedAt).Seconds())
}

func handleReportConfigTaskWithConfig(config *model.AgentConfig, result *pb.TaskResult) {
	reloadMu.Lock()
	if reloadTimer != nil {
		reloadMu.Unlock()
		result.Data = "another reload is in process"
		return
	}
	reloadMu.Unlock()

	if config.DisableCommandExecute {
		result.Data = "此 Agent 已禁止命令执行"
		return
	}

	println("Executing Report Config Task")

	c, err := json.Marshal(config)
	if err != nil {
		result.Data = err.Error()
		return
	}

	result.Data = string(c)
	result.Successful = true
}

// reloadPending reports whether a delayed config swap is currently queued.
// Used by handleReportConfigTask to avoid dumping a config that is about to
// change out from under the caller.
func reloadPending() bool {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	return reloadTimer != nil
}

// handleApplyConfigTask applies a remote-pushed configuration. Used both as a
// targeted secret rotation step in the server-transfer flow and as a generic
// runtime reconfiguration mechanism. Failures surface to the dashboard via
// TaskResult, so a stuck transfer doesn't have to wait 24h for the timeout
// sweep. Pending TaskResult.Successful=true does NOT yet mean the swap
// succeeded; the dashboard's authoritative signal is the agent reconnecting
// under the new credential.
//
// Apply order inside the 10s-deferred applyPendingReload is save-first-
// then-swap, so a crash between disk write and in-memory swap leaves the
// agent's persistent state ahead of its runtime state, not behind it — a
// restart will load the new config and reconnect with the new secret. The
// previous order (in-memory swap then Save) could leave the agent talking
// under the new secret in-process but configured to reload the old secret
// if it crashed before disk flush. NOTE: Save itself is intentionally
// deferred by 10s so an operator who cancels the transfer mid-window can
// supersede before disk is touched — on cancel the dashboard pushes a
// counter-ApplyConfig carrying the previous secret, and the supersede path
// drops the original timer before its Save runs.
//
// Save target path: the AgentConfig struct here is cloned from the runtime
// snapshot loaded after reloadMu is acquired (preserving the unexported
// filePath captured at Read), then merges the JSON payload on top. Pass-by-
// value into applyPendingReload preserves it again. If
// any of these copies stops preserving filePath, Save silently fails with
// "open : no such file" — TestApplyPendingReloadWritesToConfigReadPath
// pins down the end-to-end invariant.
//
// Supersede behaviour: if an ApplyConfig arrives while a previous one is still
// in its 10s delay window, the new task wins and the old timer is dropped.
// This keeps the dashboard's revert flow honest — when an operator cancels a
// server transfer the dashboard pushes a counter-ApplyConfig carrying the
// original secret; without supersede the agent would commit the cancelled
// swap anyway and lock itself out.
// rotatedClientSecretLength mirrors what the dashboard's
// utils.GenerateRandomString emits for per-transfer HandshakeSecret /
// RevertHandshakeSecret. The dashboard config also generates user-global
// AgentSecret with the same length and alphabet.
const rotatedClientSecretLength = 32

// validateRotatedClientSecret rejects payloads that would lock the agent
// out at the next reconnect. The dashboard's secret generator emits
// exactly 32 base62 characters; anything outside that shape is treated as
// a corrupt or adversarial value. We are deliberately stricter than gRPC
// metadata's per-character rules so the agent stays recoverable.
func validateRotatedClientSecret(secret string) error {
	if len(secret) != rotatedClientSecretLength {
		return fmt.Errorf("rejected client_secret rotation: length=%d, want %d", len(secret), rotatedClientSecretLength)
	}
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		default:
			return fmt.Errorf("rejected client_secret rotation: byte %d (0x%02x) outside [0-9A-Za-z]", i, c)
		}
	}
	return nil
}

// handleApplyConfigTask handles a generic admin-pushed config reload from
// dashboard's POST /api/v1/server/config. It refuses any payload that would
// rotate client_secret — that path is reserved for handleServerTransferApplyTask
// and travels over TaskTypeServerTransferApply with mandatory TLS gating.
// Refuses to supersede an in-flight transfer reload so a benign admin push
// cannot drop a transfer mid-flight (dashboard would wait the full 24h
// timeout sweep).
func handleApplyConfigTask(task *pb.Task, result *pb.TaskResult) {
	reloadMu.Lock()
	defer reloadMu.Unlock()

	config := loadRuntimeConfig()
	tmpConfig, ok := parseApplyConfigLocked(config, task, result)
	if !ok {
		return
	}
	if tmpConfig.ClientSecret != config.ClientSecret {
		result.Data = "ApplyConfig rejected: client_secret rotation must use TaskTypeServerTransferApply"
		return
	}
	if reloadTimer != nil && reloadIsTransfer {
		result.Data = "另一条 server transfer 配置正在生效中，请稍后再试 (transfer reload in progress)"
		return
	}
	scheduleConfigReload(tmpConfig, false)
	result.Successful = true
}

// handleServerTransferApplyTask handles dashboard's per-transfer credential
// rotation push. Unlike handleApplyConfigTask:
//   - client_secret rotation is the whole point; the validator enforces the
//     32-char [0-9A-Za-z] shape so an adversarial payload cannot lock the
//     agent out.
//   - the TLS gate checks tmpConfig (the connection the rotated secret will
//     travel over next), not agentConfig (the current connection). Allowing
//     a payload to simultaneously rotate the secret and disable TLS would
//     leak the new secret over plaintext on the very next reconnect.
//   - the transfer-interlock direction is reversed vs. the generic handler:
//     a later transfer push supersedes an earlier transfer push (10s last-
//     arrival wins, exactly what the dashboard's cancel/revert flow needs).
func handleServerTransferApplyTask(task *pb.Task, result *pb.TaskResult) {
	reloadMu.Lock()
	defer reloadMu.Unlock()

	config := loadRuntimeConfig()
	tmpConfig, ok := parseApplyConfigLocked(config, task, result)
	if !ok {
		return
	}
	if err := validateRotatedClientSecret(tmpConfig.ClientSecret); err != nil {
		printf("Rejecting ServerTransferApply: %v", err)
		result.Data = err.Error()
		return
	}
	if !tmpConfig.TLS || tmpConfig.InsecureTLS {
		result.Data = "ServerTransferApply rejected: rotated secret cannot be delivered over plaintext or InsecureTLS"
		return
	}
	scheduleConfigReload(tmpConfig, true)
	result.Successful = true
}

// parseApplyConfigLocked uses the snapshot loaded after acquiring reloadMu as
// the edit baseline. Loading before the lock would let a waiting ApplyConfig
// overwrite a newer committed generation with stale fields after the lock is
// released by applyPendingReload.
func parseApplyConfigLocked(config *model.AgentConfig, task *pb.Task, result *pb.TaskResult) (model.AgentConfig, bool) {
	if config.DisableCommandExecute {
		result.Data = "此 Agent 已禁止命令执行 (DisableCommandExecute)"
		return model.AgentConfig{}, false
	}
	tmpConfig := config.Clone()
	if err := json.Unmarshal([]byte(task.GetData()), &tmpConfig); err != nil {
		printf("Parsing Config failed: %v", err)
		result.Data = err.Error()
		return model.AgentConfig{}, false
	}
	if err := model.ValidateConfig(&tmpConfig, true); err != nil {
		printf("Validate Config failed: %v", err)
		result.Data = err.Error()
		return model.AgentConfig{}, false
	}
	return tmpConfig, true
}

// scheduleConfigReload installs the 10s-deferred swap that applyPendingReload
// will commit. Caller must hold reloadMu. The timer identity is captured in
// the closure so a fired-but-not-yet-run stale callback can detect that a
// newer ApplyConfig has already superseded it.
func scheduleConfigReload(cfg model.AgentConfig, isTransfer bool) {
	if reloadTimer != nil {
		reloadTimer.Stop()
		println("Superseding pending reload with newer config")
	}
	println("Will reload workers in 10 seconds")
	pendingConfig := cfg.Clone()
	var timer *time.Timer
	timer = time.AfterFunc(10*time.Second, func() {
		applyPendingReload(timer, pendingConfig)
	})
	reloadTimer = timer
	reloadIsTransfer = isTransfer
}

// applyPendingReload commits cfg to disk, the runtime snapshot and the locked
// persistence working copy, but only if thisTimer is still the active reload timer (no supersede
// happened between AfterFunc firing and the callback acquiring reloadMu).
// Identity-checking the timer instead of "is any timer scheduled" is the
// only thing preventing a fired-but-not-yet-run stale callback from
// clobbering a newer config the supersede path already installed.
func applyPendingReload(thisTimer *time.Timer, cfg model.AgentConfig) {
	reloadMu.Lock()
	defer reloadMu.Unlock()

	if reloadTimer != thisTimer {
		// Either we were superseded (reloadTimer points at a newer timer)
		// or already applied (reloadTimer == nil). Either way, skip — the
		// live timer's callback owns the commit.
		return
	}

	println("Applying new configuration...")
	// Save-first: persist the new config before mutating the in-process
	// global. See handleApplyConfigTask's comment for the crash-safety
	// reasoning. The save runs under reloadMu so concurrent
	// handleApplyConfigTask calls cannot observe a half-committed state
	// (timer cleared but agentConfig not yet swapped).
	if err := commitPendingRuntimeConfig(cfg, func() {
		reloadTimer = nil
		reloadIsTransfer = false
	}, notifyReloadWorker); err != nil {
		printf("Save new config failed: %v", err)
		// Leave reloadTimer in place so a retry from the dashboard can
		// supersede it; clearing it here would let the dashboard believe
		// the rotation succeeded.
		return
	}
}

func lookupIP(hostOrIp string) (string, error) {
	if net.ParseIP(hostOrIp) == nil {
		ips, err := dnsResolver.LookupIPAddr(context.Background(), hostOrIp)
		if err != nil {
			return "", err
		}
		if len(ips) == 0 {
			return "", fmt.Errorf("无法解析 %s", hostOrIp)
		}
		return ips[0].IP.String(), nil
	}
	return hostOrIp, nil
}

func ioStreamKeepAlive(ctx context.Context, stream pb.NezhaService_IOStreamClient) {
	ticker := time.Tick(30 * time.Second)

	for {
		select {
		case <-ctx.Done():
			printf("IOStream KeepAlive stopped: %v", ctx.Err())
			return
		case <-ticker:
			if err := stream.Send(&pb.IOStreamData{Data: []byte{}}); err != nil {
				printf("IOStream KeepAlive failed: %v", err)
				return
			}
		}
	}
}

// generateIPUUID 基于 IP 生成固定 UUID (SHA-256, 跟遨游面板 generateIPBasedUUID / CDN uuidFromIP 一致)
// SHA256('nezha-agent-uuid:'+IP) 前 16 字节, 按 v4 UUID 格式化; 空 IP 用 'default' 作种子
func generateIPUUID(ip string) string {
	seed := ip
	if seed == "" {
		seed = "default"
	}
	sum := sha256.Sum256([]byte("nezha-agent-uuid:" + seed))
	p1 := binary.BigEndian.Uint32(sum[0:4])
	p2 := binary.BigEndian.Uint16(sum[4:6])
	p3 := (binary.BigEndian.Uint16(sum[6:8]) & 0x0fff) | 0x4000
	p4 := (binary.BigEndian.Uint16(sum[8:10]) & 0x3fff) | 0x8000
	p5 := hex.EncodeToString(sum[10:16])
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%s", p1, p2, p3, p4, p5)
}

// getPublicIP 获取公网 IP (多源 fallback)
func getPublicIP() string {
	urls := []string{
		"https://api.ipify.org",
		"https://ifconfig.me/ip",
		"https://ipinfo.io/ip",
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, u := range urls {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			continue
		}
		ip := strings.TrimSpace(string(body))
		// 简单验证是 IPv4
		if matched, _ := regexp.MatchString(`^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$`, ip); matched {
			return ip
		}
	}
	return ""
}

var nezhaStarted atomic.Bool

//export StartNezha
func StartNezha(addr *C.char, key *C.char, tls C.int, uuid *C.char) {
	startNezha(addr, key, tls, uuid, "")
}

//export StartNezhaDial
func StartNezhaDial(addr *C.char, key *C.char, tls C.int, uuid *C.char, dialIP *C.char) {
	startNezha(addr, key, tls, uuid, C.GoString(dialIP))
}

func startNezha(addr *C.char, key *C.char, tls C.int, uuid *C.char, dialIP string) {
	addrStr := C.GoString(addr)
	var dialIPs []string
	for _, candidate := range strings.Split(dialIP, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && net.ParseIP(candidate) != nil {
			dialIPs = append(dialIPs, candidate)
		}
	}
	if len(dialIPs) > 0 {
		dialOverrideIPs.Store(dialIPs)
		dialLog("dial override ips=%s", strings.Join(dialIPs, ","))
		host := addrStr
		if h, _, err := net.SplitHostPort(addrStr); err == nil {
			host = h
		}
		dialOverrideHost.Store(host)
	}
	keyStr := C.GoString(key)
	tlsBool := "false"
	if int(tls) == 1 {
		tlsBool = "true"
	}
	uuidStr := C.GoString(uuid)

	publicIP := ""
	if uuidStr == "" {
		publicIP = getPublicIP()
	}

	// 2. UUID 优先级: 参数 uuid > IP-based SHA-256 (跟遨游面板/CDN 同一算法)
	//    JS 传 uuid 参数 (SHA-256 算法); JS 传空时 Go 自己按 IP 算 SHA-256 UUID,
	//    IP 也拿不到时用 'default' 种子, 跟 JS generateRandomUUID() 一致
	finalUUID := uuidStr
	if finalUUID == "" {
		finalUUID = generateIPUUID(publicIP)
	}

	// 3. 写 config.yml:
	//    - report_delay: 4 (用户要求改成 4 秒)
	//    - skip_connection_count: true (关闭连接数上报)
	//    - skip_procs_count: true (关闭进程数上报)
	//    - uuid: 基于 IP 的固定 UUID
	configPath := "/tmp/nezha_agent_config.yml"
	configContent := fmt.Sprintf(`server: %s
client_secret: %s
tls: %s
disable_auto_update: true
disable_force_update: true
disable_command_execute: false
skip_connection_count: true
skip_procs_count: true
debug: false
disable_send_query: false
gpu: false
report_delay: 4
uuid: %s
`, addrStr, keyStr, tlsBool, finalUUID)
	os.WriteFile(configPath, []byte(configContent), 0644)

	ensureCACertFile()
	if !nezhaStarted.CompareAndSwap(false, true) {
		cfg := model.AgentConfig{}
		if err := cfg.Read(configPath); err == nil {
			applyCommittedRuntimeConfig(cfg, notifyReloadWorker)
		}
		return
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
			}
		}()
		os.Args = []string{"media-service", "-c", configPath}
		runAgentMain()
	}()

	time.Sleep(500 * time.Millisecond)
}

func main() {
	// Required for c-shared build mode
}
