//go:build loadtest

// Command load measures where the real router binary stops scaling.
//
// It starts the binary with throwaway state inside a network namespace that has
// only a loopback device, plays N growing Claude Code conversations against it
// and answers as api.anthropic.com itself. The router runs unmodified: it dials
// https://api.anthropic.com, which /etc/hosts of the namespace maps to 127.0.0.1.
//
//	test/load/build.sh .tmp/load-test 733449c31 4dd8f507b
//	.tmp/load-test/loadtest -router .tmp/load-test/router-4dd8f507b -agents 80 -measure 40s
//
// Useful variations:
//
//	-think 1s -stream 3s   closed loop close to saturation
//	-rate 10               open loop, 10 requests/s in total
//	-line-mbit 21.4        a shared upstream line of that speed
//	-compress              compressed upstream request bodies
//	-profile DIR           CPU, mutex, block and heap profiles (slows the router a little)
//	-agents 300 -measure 10m -router-cpus 0-7 -gen-cpus 8-15 -max-mem-mb 8000   a large host
//
// The run stops by itself when the memory limits are crossed.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type options struct {
	router, dir, out, profile, routerCPUs, genCPUs string
	agents, accounts, maxMemMB, minAvailMB, events int
	mutexFraction, blockRateNS                     int
	bodyMB, bindingsMB, rate, lineMbit             float64
	warmup, measure, think, stream, ttft           time.Duration
	keepLogs, compress                             bool
}

const insideEnv = "LOADTEST_INSIDE_NAMESPACE"

func main() {
	o := &options{}
	flag.StringVar(&o.router, "router", "", "router binary (required)")
	flag.StringVar(&o.dir, "dir", "", "parent folder for the throwaway state (default: folder of the router binary)")
	flag.StringVar(&o.out, "out", "", "append the result as one JSON line to this file")
	flag.StringVar(&o.profile, "profile", "", "write pprof files to this folder")
	flag.IntVar(&o.mutexFraction, "mutex-fraction", 5, "mutex profile fraction with -profile")
	flag.IntVar(&o.blockRateNS, "block-rate-ns", 20000, "block profile rate with -profile")
	flag.StringVar(&o.routerCPUs, "router-cpus", "2,3", "taskset list for the router")
	flag.StringVar(&o.genCPUs, "gen-cpus", "2,3", "taskset list for clients and mock upstream")
	flag.IntVar(&o.agents, "agents", 80, "parallel conversations")
	flag.IntVar(&o.accounts, "accounts", 3, "fake Claude accounts (1-9)")
	flag.Float64Var(&o.bodyMB, "body-mb", 0.57, "log-normal mean of the request body, cut at 4 MB")
	flag.Float64Var(&o.bindingsMB, "bindings-mb", 8, "size of the synthetic conversation-bindings.json")
	flag.DurationVar(&o.warmup, "warmup", 16*time.Second, "time before the measurement; at least -ttft plus -stream for a steady state")
	flag.DurationVar(&o.measure, "measure", 35*time.Second, "measured time")
	flag.DurationVar(&o.think, "think", 16*time.Second, "mean pause between two turns (exponential)")
	flag.DurationVar(&o.ttft, "ttft", 2*time.Second, "upstream time to first event")
	flag.DurationVar(&o.stream, "stream", 14*time.Second, "upstream streaming time")
	flag.IntVar(&o.events, "events", 170, "content events per answer")
	flag.Float64Var(&o.rate, "rate", 0, "open loop: total requests per second (0 = closed loop with -think)")
	flag.Float64Var(&o.lineMbit, "line-mbit", 0, "shared upstream line speed in Mbit/s (0 = unlimited)")
	flag.BoolVar(&o.compress, "compress", false, "let the router compress its upstream request bodies")
	flag.IntVar(&o.maxMemMB, "max-mem-mb", 700, "stop when router plus generator use more")
	flag.IntVar(&o.minAvailMB, "min-avail-mb", 1200, "stop when the host has less memory available")
	flag.BoolVar(&o.keepLogs, "keep-logs", false, "do not delete finished request logs during the run")
	flag.Parse()
	if err := start(o); err != nil {
		fmt.Fprintln(os.Stderr, "load test:", err)
		os.Exit(1)
	}
}

func start(o *options) error {
	if o.router == "" || flag.NArg() > 0 || o.accounts < 1 || o.accounts > 9 || o.events < 3 {
		return errors.New("bad arguments; see -help")
	}
	if os.Getenv(insideEnv) != "" {
		return run(o)
	}
	// Enter a user, network and mount namespace: no route leaves it.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command("unshare", append([]string{"-rnm", "--kill-child", "taskset", "-c", o.genCPUs, self}, os.Args[1:]...)...)
	cmd.Env = append(os.Environ(), insideEnv+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// isolate refuses to continue unless loopback is the only network device.
func isolate(dir string) error {
	devices, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, d := range devices {
		if d.Flags&net.FlagLoopback == 0 {
			return fmt.Errorf("network device %s is visible: not isolated, refusing to run", d.Name)
		}
	}
	if out, errUp := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); errUp != nil {
		return fmt.Errorf("loopback up: %w: %s", errUp, out)
	}
	if conn, errDial := net.DialTimeout("tcp", "192.0.2.1:443", time.Second); errDial == nil {
		_ = conn.Close()
		return errors.New("an outside address answered: not isolated, refusing to run")
	} else if !errors.Is(errDial, syscall.ENETUNREACH) {
		return fmt.Errorf("expected an unreachable network, got: %w", errDial)
	}
	hosts := filepath.Join(dir, "hosts")
	if err = os.WriteFile(hosts, []byte("127.0.0.1 localhost "+strings.Join(fakeHosts, " ")+"\n"), 0o644); err != nil {
		return err
	}
	if out, errMount := exec.Command("mount", "--bind", hosts, "/etc/hosts").CombinedOutput(); errMount != nil {
		return fmt.Errorf("hosts file: %w: %s", errMount, out)
	}
	return nil
}

// fixture writes config and state in the shape of production, without its data.
func fixture(o *options, dir string) error {
	for _, sub := range []string{"auths", "state", "logs"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	config := fmt.Sprintf(`config-version: 8
account-policy:
    automatic-spreading-enabled: false
    enabled: true
    observations-enabled: true
    automation: auto_expiring
    usage-history-enabled: true
    automation-required: true
    state-dir: %q
routing:
    strategy: "round-robin"
    retry: {request-retry: 3, max-retry-interval: 30}
    cooldown: {disable-cooling: false}
observability:
    logs: {request-log: true, debug: false, logging-to-file: true, logs-max-total-size-mb: 1000, error-logs-max-files: 10}
    pprof: {enable: %t, addr: "127.0.0.1:18316"}
    usage: {redis-usage-queue-retention-seconds: 60}
access:
    api-keys: [%s]
server: {host: "127.0.0.1", port: 18317, trusted-proxies: []}
management: {allow-remote: false, disable-control-panel: true, disable-auto-update-panel: true}
oauth: {auth-dir: %q}
`, filepath.Join(dir, "state"), o.profile != "", apiKey, filepath.Join(dir, "auths"))
	if o.compress { // older routers do not know these keys
		config += "upstream: {claude: {upstream-request-compression: true}, codex: {upstream-request-compression: true}}\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o600); err != nil {
		return err
	}
	c := newCorpus(1)
	for i := 1; i <= o.accounts; i++ {
		id := strconv.Itoa(i)
		auth, err := json.Marshal(map[string]any{
			"type": "claude", "email": id + "@example.invalid", "disabled": false, "id_token": "",
			"access_token": "sk-ant-oat01-loadtest-" + id, "refresh_token": "sk-ant-ort01-loadtest-" + id,
			"account_uuid": accountUUID(id), "organization_uuid": accountUUID(id), "organization_name": "Load test",
			"claude_device_ids": []string{c.hex(64)},
			"last_refresh":      time.Now().Format(time.RFC3339), "expired": time.Now().Add(30 * 24 * time.Hour).Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dir, "auths", "claude-"+id+"@example.invalid.json"), auth, 0o600); err != nil {
			return err
		}
	}
	b := []byte(`{"version":1,"records":[`)
	for float64(len(b)) < o.bindingsMB*1e6 {
		if b[len(b)-1] == '}' {
			b = append(b, ',')
		}
		b = fmt.Appendf(b, `{"key":{"caller_hash":"%s","provider":"codex","session_hash":"%s","model":"gpt-6-luna"},"owner":{"credential_id":"codex-%s@example.invalid-pro.json","account_id":"%s","workspace_id":"%s"},"completed_at":"2026-12-20T06:02:17.739314451Z"}`,
			c.hex(64), c.hex(64), c.hex(8), c.uuid(), c.uuid())
	}
	return os.WriteFile(filepath.Join(dir, "state", "conversation-bindings.json"), append(b, "]}"...), 0o600)
}

func run(o *options) (err error) {
	router, err := filepath.Abs(o.router)
	if err != nil {
		return err
	}
	if o.dir == "" {
		o.dir = filepath.Dir(router)
	}
	parent, err := filepath.Abs(o.dir)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, "run-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err = isolate(dir); err != nil {
		return err
	}
	if err = fixture(o, dir); err != nil {
		return err
	}

	led := &ledger{mark: map[string]*record{}}
	up := &upstream{opt: o, ledger: led, paths: map[string]int{}, line: line{bytes: o.lineMbit * 1e6 / 8}}
	c := newCorpus(2)
	for range 32 {
		up.replies = append(up.replies, reply(c, o.events))
	}
	if err = up.listen(filepath.Join(dir, "ca.pem")); err != nil {
		return err
	}
	agents := make([]*agent, o.agents)
	total := 0
	for i := range agents {
		// 7919 is prime: neighbours in start order get unrelated sizes.
		agents[i] = newAgent(i, bodyQuantile(i*7919%o.agents, o.agents, o.bodyMB))
		total += agents[i].size()
	}
	debug.FreeOSMemory()

	logFile, err := os.Create(filepath.Join(dir, "router.out"))
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command("taskset", "-c", o.routerCPUs, router, "--config", filepath.Join(dir, "config.yaml"), "--local-model")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, logFile, logFile
	// A clean environment: nothing of the caller's credentials or proxies.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TZ=Europe/Berlin", "SSL_CERT_FILE=" + filepath.Join(dir, "ca.pem"), "SSL_CERT_DIR=" + filepath.Join(dir, "none")}
	if o.profile != "" {
		cmd.Env = append(cmd.Env, "LOADTEST_MUTEX_FRACTION="+strconv.Itoa(o.mutexFraction), "LOADTEST_BLOCK_RATE_NS="+strconv.Itoa(o.blockRateNS))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	runtime.LockOSThread() // Pdeathsig follows the thread that started the child
	if err = cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}()
	base := "http://127.0.0.1:18317"
	if err = ready(base, exited); err != nil {
		text, _ := os.ReadFile(logFile.Name())
		log, _ := os.ReadFile(filepath.Join(dir, "logs", "main.log"))
		log = bytes.Join(slices.DeleteFunc(bytes.SplitAfter(log, []byte("\n")), func(row []byte) bool { return bytes.Contains(row, []byte("gin_logger")) }), nil)
		return fmt.Errorf("%w\n%s\n%s", err, text[max(0, len(text)-3000):], log[max(0, len(log)-5000):])
	}

	pid, cpus := cmd.Process.Pid, o.routerCPUs
	if o.genCPUs != cpus {
		cpus += "," + o.genCPUs
	}
	idle := sample(pid, cpus)
	time.Sleep(3 * time.Second)
	idleCPU := (sample(pid, cpus).cpu - idle.cpu) / 3

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &load{opt: o, base: base, ledger: led, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: o.agents, DisableCompression: true, WriteBufferSize: 64 << 10}}}
	if o.rate > 0 {
		l.starts = make(chan struct{})
		go l.arrivals(ctx, o.rate)
	}
	watch := &watcher{o: o, pid: pid, logs: filepath.Join(dir, "logs"), seen: map[string]bool{}}
	go watch.run(ctx, cancel)
	var wg sync.WaitGroup
	for _, a := range agents {
		wg.Add(1)
		go func() { defer wg.Done(); l.run(ctx, a) }()
	}
	before, t0 := sample(pid, cpus), time.Now()
	sleep(ctx, o.warmup)
	if ctx.Err() == nil { // stopped during the warm-up: report the warm-up itself
		before, t0 = sample(pid, cpus), time.Now()
	}
	if o.profile != "" && ctx.Err() == nil {
		if err = os.MkdirAll(o.profile, 0o755); err != nil {
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			fetchProfile(o.profile, "cpu", "profile?seconds="+strconv.Itoa(max(1, int(o.measure.Seconds())-1)))
		}()
		fetchProfile(o.profile, "allocs-before", "allocs")
	}
	sleep(ctx, o.measure)
	after, t1 := sample(pid, cpus), time.Now()
	if o.profile != "" && ctx.Err() == nil {
		for _, kind := range []string{"heap", "mutex", "block", "allocs", "goroutine"} {
			fetchProfile(o.profile, kind, kind)
		}
	}
	cancel()
	wg.Wait()

	res := summarize(o, led, before, after, t0, t1)
	res["router"] = filepath.Base(router)
	res["idle_cpu"] = round(idleCPU)
	res["mean_start_body_mb"] = round(float64(total) / float64(len(agents)) / 1e6)
	watch.mu.Lock()
	res["peak_rss_mb"], res["generator_peak_rss_mb"], res["stopped_early"] = watch.peak, watch.genPeak, watch.reason
	res["request_logs"], res["request_log_mb"] = watch.logCount, round(float64(watch.logBytes)/1e6)
	watch.mu.Unlock()
	// The usage ledger is written behind the requests, with several fsyncs each.
	ledgerRows, _ := os.ReadFile(filepath.Join(dir, "state", "usage.jsonl"))
	res["usage_rows"] = bytes.Count(ledgerRows, []byte("\n"))
	res["usage_rows_missing"] = led.answered() - bytes.Count(ledgerRows, []byte("\n"))
	res["upstream_connections"] = up.conns.Load()
	res["late_arrivals"] = l.waiting.Load()
	up.mu.Lock()
	res["upstream_paths"] = up.paths
	up.mu.Unlock()
	text, err := json.Marshal(res)
	if err != nil {
		return err
	}
	pretty, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(pretty))
	if o.out == "" {
		return nil
	}
	f, err := os.OpenFile(o.out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(text, '\n'))
	return errors.Join(err, f.Close())
}

func ready(base string, exited chan error) error {
	answer := "no answer"
	for range 300 {
		select {
		case err := <-exited:
			exited <- err
			return fmt.Errorf("router exited during start: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		req, _ := http.NewRequest(http.MethodGet, base+"/v1/models", nil)
		req.Header.Set("X-Api-Key", apiKey)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK && bytes.Contains(body, []byte("claude-opus-5-6")) {
			return nil
		}
		answer = resp.Status + " " + string(body[:min(len(body), 300)])
	}
	return errors.New("router did not list the Claude model within 30 s: " + answer)
}

func fetchProfile(dir, name, query string) {
	resp, err := http.Get("http://127.0.0.1:18316/debug/pprof/" + query)
	if err != nil {
		fmt.Fprintln(os.Stderr, "profile", name, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, name+".pb.gz"), data, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "profile", name, err)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// usage is one reading of the kernel's counters.
type usage struct {
	cpu, queued, gen, busy float64 // seconds; busy covers both CPU lists, all processes
	wrote, dropped, calls  float64
	system                 float64
}

func fields(path string) map[string]float64 {
	m := map[string]float64{}
	data, _ := os.ReadFile(path)
	for _, row := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(row, ":"); ok {
			m[k], _ = strconv.ParseFloat(strings.Fields(v + " 0")[0], 64)
		}
	}
	return m
}

func sample(pid int, cpus string) usage {
	u := usage{busy: cpuBusy(cpus)}
	root := fmt.Sprintf("/proc/%d/", pid)
	stat, _ := os.ReadFile(root + "stat")
	if _, rest, ok := strings.Cut(string(stat), ") "); ok {
		f := strings.Fields(rest)
		user, _ := strconv.ParseFloat(f[11], 64)
		u.system, _ = strconv.ParseFloat(f[12], 64)
		u.system /= 100
		u.cpu = user/100 + u.system
	}
	tasks, _ := filepath.Glob(root + "task/*/schedstat")
	for _, t := range tasks {
		data, _ := os.ReadFile(t)
		if f := strings.Fields(string(data)); len(f) > 1 {
			wait, _ := strconv.ParseFloat(f[1], 64)
			u.queued += wait / 1e9
		}
	}
	io := fields(root + "io")
	u.wrote, u.dropped, u.calls = io["write_bytes"], io["cancelled_write_bytes"], io["syscw"]
	var self syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &self)
	u.gen = float64(self.Utime.Nano()+self.Stime.Nano()) / 1e9
	return u
}

// watcher records memory, removes finished request logs and stops the run
// before it can hurt the host.
type watcher struct {
	o             *options
	pid           int
	logs          string
	mu            sync.Mutex
	peak, genPeak float64
	reason        string
	logCount      int
	logBytes      int64
	seen          map[string]bool // with -keep-logs
}

func (w *watcher) run(ctx context.Context, stop func()) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		rss := fields(fmt.Sprintf("/proc/%d/status", w.pid))["VmRSS"] / 1024
		gen := fields("/proc/self/status")["VmRSS"] / 1024
		avail := fields("/proc/meminfo")["MemAvailable"] / 1024
		w.mu.Lock()
		w.peak, w.genPeak = max(w.peak, math.Round(rss)), max(w.genPeak, math.Round(gen))
		if rss == 0 {
			w.reason = "router is gone"
		} else if rss+gen > float64(w.o.maxMemMB) {
			w.reason = fmt.Sprintf("memory limit: router %.0f MB + generator %.0f MB", rss, gen)
		} else if avail < float64(w.o.minAvailMB) {
			w.reason = fmt.Sprintf("host has only %.0f MB available", avail)
		}
		if i%5 == 0 {
			w.sweep()
		}
		reason := w.reason
		w.mu.Unlock()
		if reason != "" {
			stop()
			return
		}
	}
}

// sweep deletes finished request logs after three seconds. The kernel has not
// written them out by then, so long runs neither fill nor wear the disk, while
// the router's own write counters still include them.
func (w *watcher) sweep() {
	files, _ := filepath.Glob(filepath.Join(w.logs, "v1-messages*.log"))
	for _, name := range files {
		info, err := os.Stat(name)
		if err != nil || time.Since(info.ModTime()) < 3*time.Second {
			continue
		}
		if w.seen[name] {
			continue
		}
		w.logCount++
		w.logBytes += info.Size()
		if w.o.keepLogs {
			w.seen[name] = true
		} else {
			_ = os.Remove(name)
		}
	}
}

func round(v float64) float64 { return math.Round(v*1000) / 1000 }

func quantiles(v []float64) map[string]float64 {
	slices.Sort(v)
	out := map[string]float64{"n": float64(len(v))}
	if len(v) == 0 {
		return out
	}
	for name, q := range map[string]float64{"p50": 0.5, "p90": 0.9, "p99": 0.99, "max": 1} {
		out[name] = round(v[int(math.Ceil(q*float64(len(v))))-1])
	}
	return out
}

func summarize(o *options, led *ledger, a, b usage, t0, t1 time.Time) map[string]any {
	led.mu.Lock()
	defer led.mu.Unlock()
	in := func(t time.Time) bool { return !t.IsZero() && !t.Before(t0) && t.Before(t1) }
	seconds := t1.Sub(t0).Seconds()
	var offered, forwarded, finished, stuck, sending int
	var got, want, wire float64
	var head, first, last, upload, back []float64
	bySize := map[string][]float64{}
	halves := [2][]float64{}
	accounts, failures := map[string]int{}, map[string]int{}
	for _, r := range led.all {
		if in(r.upLast) {
			forwarded++
			got += float64(r.upstreamSize)
			want += float64(r.size)
			wire += float64(r.wireSize)
			accounts[r.account]++
			upload = append(upload, r.upLast.Sub(r.upFirst).Seconds())
		}
		if in(r.upReply) && !r.reply.IsZero() {
			back = append(back, r.reply.Sub(r.upReply).Seconds())
		}
		if in(r.done) {
			finished++
			if r.err != "" || r.status != http.StatusOK {
				failures[strconv.Itoa(r.status)+" "+r.err[:min(len(r.err), 200)]]++
			}
		}
		if r.sent.IsZero() && r.done.IsZero() {
			sending++
		}
		if !in(r.sent) {
			continue
		}
		offered++
		if r.upLast.IsZero() {
			stuck++
			continue
		}
		delay := r.upLast.Sub(r.sent).Seconds()
		head = append(head, r.upHead.Sub(r.sent).Seconds())
		first = append(first, r.upFirst.Sub(r.sent).Seconds())
		last = append(last, delay)
		class := "0.0-0.5 MB"
		if r.size >= 1_500_000 {
			class = "1.5-4.0 MB"
		} else if r.size >= 500_000 {
			class = "0.5-1.5 MB"
		}
		bySize[class] = append(bySize[class], delay)
		half := 0
		if r.sent.Sub(t0) > t1.Sub(t0)/2 {
			half = 1
		}
		halves[half] = append(halves[half], delay)
	}
	per := max(1, float64(forwarded))
	sizes := map[string]any{}
	for k, v := range bySize {
		sizes[k] = quantiles(v)
	}
	return map[string]any{
		"agents": o.agents, "seconds": round(seconds), "think": o.think.String(), "stream": o.stream.String(), "rate": o.rate, "line_mbit": o.lineMbit,
		"router_cpus": o.routerCPUs, "generator_cpus": o.genCPUs, "profiled": o.profile != "",
		"sent_per_s": round(float64(offered) / seconds), "forwarded_per_s": round(float64(forwarded) / seconds), "finished_per_s": round(float64(finished) / seconds),
		"mbit_per_s": round(wire * 8 / 1e6 / seconds), "mean_body_mb": round(got / per / 1e6), "forwarded_to_sent_bytes": round(got / max(1, want)),
		"compress": o.compress, "mean_wire_body_mb": round(wire / per / 1e6), "wire_to_plain_bytes": round(wire / max(1, got)),
		"added_delay_header_s": quantiles(head), "added_delay_first_byte_s": quantiles(first), "added_delay_last_byte_s": quantiles(last),
		"added_delay_last_byte_by_size_s": sizes, "added_delay_first_half_s": quantiles(halves[0]), "added_delay_second_half_s": quantiles(halves[1]),
		"upload_s": quantiles(upload), "first_event_delay_s": quantiles(back),
		"never_reached_upstream": stuck, "still_uploading_at_end": sending,
		"router_cpu_s_per_request": round((b.cpu - a.cpu) / per), "router_system_cpu_s_per_request": round((b.system - a.system) / per),
		"router_cores": round((b.cpu - a.cpu) / seconds), "router_cpu_queue_s_per_s": round((b.queued - a.queued) / seconds),
		"generator_cores":         round((b.gen - a.gen) / seconds),
		"other_processes_cores":   round((b.busy - a.busy - (b.cpu - a.cpu) - (b.gen - a.gen)) / seconds),
		"written_mb_per_request":  round((b.wrote - a.wrote) / per / 1e6),
		"write_calls_per_request": round((b.calls - a.calls) / per),
		"requests_per_account":    accounts,
		"failures":                failures,
	}
}

// cpuBusy is the total busy time of the listed CPUs, all processes included.
func cpuBusy(list string) float64 {
	want := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		from, to, ok := strings.Cut(part, "-")
		if !ok {
			to = from
		}
		lo, _ := strconv.Atoi(from)
		hi, _ := strconv.Atoi(to)
		for i := lo; i <= hi; i++ {
			want["cpu"+strconv.Itoa(i)] = true
		}
	}
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	busy := 0.0
	for sc := bufio.NewScanner(f); sc.Scan(); {
		row := strings.Fields(sc.Text())
		if len(row) < 9 || !want[row[0]] {
			continue
		}
		for _, i := range []int{1, 2, 3, 6, 7, 8} {
			v, _ := strconv.ParseFloat(row[i], 64)
			busy += v / 100
		}
	}
	return busy
}
