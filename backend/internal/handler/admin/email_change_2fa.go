package admin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/gin-gonic/gin"
)

const (
	change2FATimeout        = 10 * time.Minute
	change2FAPythonTimeoutS = 540
	change2FALogCap         = 500
	totpRunIdle             = ""
	totpRunRunning          = "running"
	totpRunSuccess          = "success"
	totpRunFailed           = "failed"
)

type change2FAExecFunc func(ctx context.Context, cfg change2FAExecConfig) (stdout io.ReadCloser, wait func() error, kill func())

type change2FAExecConfig struct {
	Email    string
	Password string
	Secret   string
	Timeout  time.Duration
	Proxy    string
}

type change2FAEvent struct {
	Type          string `json:"type"`
	Message       string `json:"message,omitempty"`
	Secret        string `json:"secret,omitempty"`
	Success       bool   `json:"success,omitempty"`
	Error         string `json:"error,omitempty"`
	ErrorKind     string `json:"error_kind,omitempty"`
	AccountState  string `json:"account_state,omitempty"`
	Plan          string `json:"plan,omitempty"`
	LoginVerified bool   `json:"login_verified,omitempty"`
	PlanSource    string `json:"plan_source,omitempty"`
	PlanExpires   string `json:"plan_expires,omitempty"`
	UsageSummary  string `json:"usage_summary,omitempty"`
}

var (
	change2FAActive sync.Map
	change2FAExec   change2FAExecFunc
)

func setChange2FAExecForTest(fn change2FAExecFunc) func() {
	prev := change2FAExec
	change2FAExec = fn
	return func() { change2FAExec = prev }
}

// Change2FALogLine is one persisted / streamed 2FA rotation log line.
type Change2FALogLine struct {
	Time    string `json:"time,omitempty"`
	Level   string `json:"level,omitempty"`
	Message string `json:"message"`
}

type change2FAJob struct {
	id           int64
	mu           sync.Mutex
	cancel       context.CancelFunc
	kill         func()
	cancelled    bool
	logs         []Change2FALogLine
	status       string
	errMsg       string
	secret       string
	accountState string
	plan         string
	success      bool
	gotResult    bool
	done         bool
}

type change2FAJobSnapshot struct {
	logs         []Change2FALogLine
	cancelled    bool
	status       string
	errMsg       string
	secret       string
	accountState string
	plan         string
	success      bool
	gotResult    bool
	done         bool
}

func (j *change2FAJob) snapshot() change2FAJobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return change2FAJobSnapshot{
		logs:         append([]Change2FALogLine(nil), j.logs...),
		status:       j.status,
		errMsg:       j.errMsg,
		secret:       j.secret,
		accountState: j.accountState,
		plan:         j.plan,
		success:      j.success,
		gotResult:    j.gotResult,
		done:         j.done,
		cancelled:    j.cancelled,
	}
}

func (j *change2FAJob) setCancel(cancel context.CancelFunc) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cancel = cancel
}

func (j *change2FAJob) setKill(kill func()) bool {
	j.mu.Lock()
	j.kill = kill
	cancelled := j.cancelled
	j.mu.Unlock()
	return cancelled
}

func (j *change2FAJob) requestCancel() bool {
	j.mu.Lock()
	if j.done {
		j.mu.Unlock()
		return false
	}
	if j.cancelled {
		cancel := j.cancel
		kill := j.kill
		j.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if kill != nil {
			kill()
		}
		return true
	}
	j.cancelled = true
	cancel := j.cancel
	kill := j.kill
	j.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if kill != nil {
		kill()
	}
	return true
}

func (j *change2FAJob) appendLog(level, message string) Change2FALogLine {
	line := Change2FALogLine{
		Time:    time.Now().UTC().Format(time.RFC3339),
		Level:   level,
		Message: message,
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.logs = append(j.logs, line)
	if len(j.logs) > change2FALogCap {
		j.logs = append([]Change2FALogLine(nil), j.logs[len(j.logs)-change2FALogCap:]...)
	}
	return line
}

func (j *change2FAJob) setSecret(secret string) {
	if secret == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.secret = secret
}

func (j *change2FAJob) finish(success bool, errMsg, secret, accountState, plan string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.gotResult = true
	j.done = true
	j.success = success
	if success {
		j.status = totpRunSuccess
		j.errMsg = ""
	} else {
		j.status = totpRunFailed
		j.errMsg = errMsg
	}
	if secret != "" {
		j.secret = secret
	}
	if accountState != "" {
		j.accountState = accountState
	}
	if plan != "" {
		j.plan = plan
	}
}

func loadChange2FAJob(id int64) *change2FAJob {
	value, ok := change2FAActive.Load(id)
	if !ok {
		return nil
	}
	job, _ := value.(*change2FAJob)
	return job
}

// Change2FA streams a headless 2FA rotation for one 2FA mailbox record.
// POST /api/v1/admin/emails/:id/change-2fa
func (h *EmailManagementHandler) Change2FA(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	rec, err := h.FindEmailRecordByID(c.Request.Context(), id)
	if err != nil {
		response.NotFound(c, err.Error())
		return
	}
	if rec.Type != emailType2FA {
		response.BadRequest(c, "只有 2FA 邮箱记录支持更换 2FA")
		return
	}
	if strings.TrimSpace(rec.Email) == "" || rec.Password == "" || strings.TrimSpace(rec.TotpSecret) == "" {
		response.BadRequest(c, "邮箱记录缺少邮箱、密码或 2FA 密钥")
		return
	}
	if existing := loadChange2FAJob(id); existing != nil && !existing.snapshot().done {
		h.followChange2FAJob(c, existing)
		return
	}
	job := &change2FAJob{id: id, status: totpRunRunning}
	if actual, loaded := change2FAActive.LoadOrStore(id, job); loaded {
		existing, _ := actual.(*change2FAJob)
		if existing != nil && !existing.snapshot().done {
			h.followChange2FAJob(c, existing)
			return
		}
		change2FAActive.Store(id, job)
	}

	if err := h.patchEmailRecord(context.Background(), id, func(item *EmailRecord) {
		item.TotpRunStatus = totpRunRunning
		item.TotpError = ""
		item.TotpLog = nil
	}); err != nil {
		change2FAActive.Delete(id)
		response.ErrorFrom(c, err)
		return
	}

	recCopy := *rec
	proxy := parseChange2FAProxy(c)
	go h.runChange2FAJob(job, &recCopy, proxy)
	h.followChange2FAJob(c, job)
}

func (h *EmailManagementHandler) runChange2FAJob(job *change2FAJob, rec *EmailRecord, proxy string) {
	ctx := context.Background()
	defer change2FAActive.Delete(job.id)

	runCtx, cancel := context.WithTimeout(ctx, change2FATimeout)
	job.setCancel(cancel)
	defer cancel()

	execFn := change2FAExec
	if execFn == nil {
		execFn = defaultChange2FAExec
	}
	if proxy != "" {
		job.appendLog("info", "运行代理："+maskChange2FAProxy(proxy))
	} else {
		job.appendLog("info", "运行代理：直连")
	}
	stdout, wait, kill := execFn(runCtx, change2FAExecConfig{
		Email:    rec.Email,
		Password: rec.Password,
		Secret:   rec.TotpSecret,
		Timeout:  change2FAPythonTimeoutS * time.Second,
		Proxy:    proxy,
	})
	failStart := func(errMsg string) {
		job.appendLog("error", errMsg)
		job.finish(false, errMsg, "", "", "")
		_ = h.finishChange2FA(ctx, job.id, false, errMsg, "", "", "", job.snapshot().logs)
	}
	if stdout == nil || wait == nil {
		failStart("无法启动换 2FA 进程")
		return
	}
	if job.setKill(kill) {
		failStart("更换 2FA 已中断")
		return
	}
	var waitErr error
	var waitOnce sync.Once
	reap := func() {
		waitOnce.Do(func() {
			if wait != nil {
				waitErr = wait()
			}
		})
	}
	defer func() {
		if kill != nil {
			kill()
		}
		reap()
	}()

	logCount := 0
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var evt change2FAEvent
		if err := json.Unmarshal([]byte(line), &evt); err != nil || evt.Type == "" {
			job.appendLog("info", line)
			logCount++
			if logCount%10 == 0 {
				_ = h.persistChange2FALogs(ctx, job)
			}
			continue
		}
		switch evt.Type {
		case "log":
			msg := strings.TrimSpace(evt.Message)
			if msg == "" {
				msg = line
			}
			job.appendLog("info", msg)
			logCount++
			if logCount%10 == 0 {
				_ = h.persistChange2FALogs(ctx, job)
			}
		case "checkpoint":
			secret := strings.TrimSpace(evt.Secret)
			if secret != "" {
				if normalized, nerr := reauthorize.NormalizeTotpSecret(secret); nerr == nil {
					secret = normalized
				}
				job.setSecret(secret)
				job.appendLog("success", "新 2FA 密钥已保存")
				if err := h.patchEmailRecord(ctx, job.id, func(item *EmailRecord) {
					item.TotpSecret = secret
					item.TotpLog = job.snapshot().logs
				}); err != nil {
					job.appendLog("error", "保存新 2FA 密钥失败："+err.Error())
				}
			}
		case "result":
			secret := strings.TrimSpace(evt.Secret)
			if secret != "" {
				if normalized, nerr := reauthorize.NormalizeTotpSecret(secret); nerr == nil {
					secret = normalized
				}
			}
			errMsg := strings.TrimSpace(evt.Error)
			if !evt.Success && errMsg == "" {
				errMsg = "更换 2FA 失败"
			}
			if evt.Success {
				job.appendLog("success", "2FA 更换完成")
			} else {
				job.appendLog("error", errMsg)
			}
			job.finish(evt.Success, errMsg, secret, evt.AccountState, evt.Plan)
			_ = h.finishChange2FA(ctx, job.id, evt.Success, errMsg, secret, evt.AccountState, evt.Plan, job.snapshot().logs)
			return
		default:
			job.appendLog("info", line)
		}
	}
	scanErr := scanner.Err()
	reap()
	snap := job.snapshot()
	if snap.gotResult {
		return
	}
	errMsg := "更换 2FA 进程异常结束"
	if snap.cancelled {
		errMsg = "更换 2FA 已中断"
	} else if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			errMsg = "更换 2FA 超时"
		} else {
			errMsg = "更换 2FA 已中断"
		}
	} else if waitErr != nil {
		errMsg = waitErr.Error()
	} else if scanErr != nil {
		errMsg = scanErr.Error()
	}
	job.appendLog("error", errMsg)
	job.finish(false, errMsg, snap.secret, snap.accountState, snap.plan)
	_ = h.finishChange2FA(ctx, job.id, false, errMsg, snap.secret, snap.accountState, snap.plan, job.snapshot().logs)
}

func (h *EmailManagementHandler) followChange2FAJob(c *gin.Context, job *change2FAJob) {
	stream := &sseStream{c: c}
	stream.begin()
	cursor := 0
	sentCheckpoint := false
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	clientCtx := c.Request.Context()
	for {
		snap := job.snapshot()
		for cursor < len(snap.logs) {
			stream.event("log", change2FALogLineJSON(snap.logs[cursor]))
			cursor++
		}
		if snap.secret != "" && !sentCheckpoint {
			payload, _ := json.Marshal(map[string]any{"secret": snap.secret})
			stream.event("checkpoint", string(payload))
			sentCheckpoint = true
		}
		if snap.done {
			payload, _ := json.Marshal(map[string]any{
				"success":       snap.success,
				"message":       snap.errMsg,
				"secret":        snap.secret,
				"account_state": snap.accountState,
				"plan":          snap.plan,
			})
			stream.event("result", string(payload))
			return
		}
		select {
		case <-clientCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// GetChange2FALog returns persisted or in-flight 2FA rotation logs.
// GET /api/v1/admin/emails/:id/change-2fa/log
func (h *EmailManagementHandler) GetChange2FALog(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	rec, err := h.FindEmailRecordByID(c.Request.Context(), id)
	if err != nil {
		response.NotFound(c, err.Error())
		return
	}
	logs := rec.TotpLog
	if logs == nil {
		logs = []Change2FALogLine{}
	}
	status := rec.TotpRunStatus
	errMsg := rec.TotpError
	secret := rec.TotpSecret
	running := false
	if job := loadChange2FAJob(id); job != nil {
		snap := job.snapshot()
		logs = snap.logs
		if logs == nil {
			logs = []Change2FALogLine{}
		}
		status = snap.status
		errMsg = snap.errMsg
		if snap.secret != "" {
			secret = snap.secret
		}
		running = !snap.done
	}
	response.Success(c, gin.H{
		"status":  status,
		"error":   errMsg,
		"secret":  secret,
		"running": running,
		"logs":    logs,
	})
}

// CancelChange2FA stops an in-flight headless 2FA rotation.
// POST /api/v1/admin/emails/:id/change-2fa/cancel
func (h *EmailManagementHandler) CancelChange2FA(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	job := loadChange2FAJob(id)
	if job == nil || job.snapshot().done {
		response.BadRequest(c, "没有正在运行的更换 2FA 任务")
		return
	}
	if !job.requestCancel() {
		response.BadRequest(c, "没有正在运行的更换 2FA 任务")
		return
	}
	job.appendLog("warn", "更换 2FA 已中断")
	response.Success(c, gin.H{"cancelled": true, "running": true})
}

func (h *EmailManagementHandler) persistChange2FALogs(ctx context.Context, job *change2FAJob) error {
	snap := job.snapshot()
	return h.patchEmailRecord(ctx, job.id, func(item *EmailRecord) {
		item.TotpLog = append([]Change2FALogLine(nil), snap.logs...)
		if snap.secret != "" {
			item.TotpSecret = snap.secret
		}
	})
}

func change2FALogJSON(message string) string {
	return change2FALogLineJSON(Change2FALogLine{Level: "info", Message: message})
}

func change2FALogLineJSON(line Change2FALogLine) string {
	level := strings.TrimSpace(line.Level)
	if level == "" {
		level = "info"
	}
	payload, _ := json.Marshal(map[string]any{
		"level":   level,
		"message": line.Message,
		"time":    line.Time,
	})
	return string(payload)
}

func (h *EmailManagementHandler) reconcileStaleTotpRunsLocked(ctx context.Context, state *emailManagementState) error {
	if state == nil {
		return nil
	}
	now := time.Now().UTC()
	changed := false
	for i := range state.Items {
		item := &state.Items[i]
		if item.TotpRunStatus != totpRunRunning {
			continue
		}
		if _, running := change2FAActive.Load(item.ID); running {
			continue
		}
		item.TotpRunStatus = totpRunFailed
		if strings.TrimSpace(item.TotpError) == "" {
			item.TotpError = "更换 2FA 任务中断"
		}
		item.UpdatedAt = now
		changed = true
	}
	if !changed {
		return nil
	}
	return h.save(ctx, state)
}

func (h *EmailManagementHandler) patchEmailRecord(ctx context.Context, id int64, mutate func(*EmailRecord)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(ctx)
	if err != nil {
		return err
	}
	for i := range state.Items {
		if state.Items[i].ID != id {
			continue
		}
		mutate(&state.Items[i])
		state.Items[i].UpdatedAt = time.Now().UTC()
		return h.save(ctx, state)
	}
	return fmt.Errorf("email record not found: %d", id)
}

func (h *EmailManagementHandler) finishChange2FA(ctx context.Context, id int64, success bool, errMsg, secret, accountState, plan string, logs []Change2FALogLine) error {
	now := time.Now().UTC()
	return h.patchEmailRecord(ctx, id, func(item *EmailRecord) {
		if success {
			item.TotpRunStatus = totpRunSuccess
			item.TotpError = ""
		} else {
			item.TotpRunStatus = totpRunFailed
			item.TotpError = errMsg
		}
		if secret != "" {
			item.TotpSecret = secret
		}
		if accountState != "" {
			item.TotpAccountState = accountState
		}
		if plan != "" {
			item.TotpPlan = plan
		}
		if success || secret != "" {
			item.TotpChangedAt = &now
		}
		if logs != nil {
			item.TotpLog = append([]Change2FALogLine(nil), logs...)
		}
	})
}

func defaultChange2FAExec(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
	python, root, err := resolveChange2FAPython()
	if err != nil {
		return errorReader(err), func() error { return err }, func() {}
	}
	script := filepath.Join(root, "change2fa_job.py")
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = change2FAPythonTimeoutS * time.Second
	}
	cmd := exec.CommandContext(ctx, python, "-u", script)
	cmd.Dir = root
	cmd.Env = change2FACommandEnv(python, root, cfg, timeout)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errorReader(err), func() error { return err }, func() {}
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return errorReader(err), func() error { return err }, func() {}
	}
	kill := func() {
		killChange2FAProcess(cmd)
	}
	wait := func() error {
		err := cmd.Wait()
		return err
	}
	return stdout, wait, kill
}

func resolveChange2FAPython() (python string, root string, err error) {
	envPython := strings.TrimSpace(os.Getenv("CHANGE2FA_PYTHON"))
	envRoot := strings.TrimSpace(os.Getenv("CHANGE2FA_ROOT"))
	roots := change2FARootCandidates(envRoot)
	tried := make([]string, 0, len(roots)+2)

	if envPython != "" && fileExists(envPython) {
		inferred := envRoot
		if inferred == "" {
			inferred = inferChange2FARootFromPython(envPython)
		}
		if inferred != "" && fileExists(filepath.Join(inferred, "change2fa_job.py")) {
			return envPython, inferred, nil
		}
		for _, candidate := range roots {
			if fileExists(filepath.Join(candidate, "change2fa_job.py")) {
				return envPython, candidate, nil
			}
		}
		tried = append(tried, envPython)
	}

	for _, candidate := range roots {
		script := filepath.Join(candidate, "change2fa_job.py")
		if !fileExists(script) {
			tried = append(tried, script)
			continue
		}
		py := strings.TrimSpace(envPython)
		if py == "" {
			py = defaultChange2FAVenvPython(candidate)
		}
		if fileExists(py) {
			return py, candidate, nil
		}
		if pathPy, lookErr := lookupChange2FAPython(); lookErr == nil && fileExists(pathPy) {
			return pathPy, candidate, nil
		}
		tried = append(tried, py)
	}

	hint := strings.Join(uniqueExisting(tried), "; ")
	if hint == "" {
		hint = strings.Join(tried, "; ")
	}
	if hint == "" {
		hint = filepath.Join("tools", "change2fa", "python")
	}
	return "", "", fmt.Errorf("找不到随包换 2FA 运行时（请解压完整 Windows 包，保留 tools\\change2fa 与 sub4api.exe 同级）：%s", hint)
}

func change2FARootCandidates(envRoot string) []string {
	var roots []string
	add := func(parts ...string) {
		filtered := make([]string, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return
			}
			filtered = append(filtered, part)
		}
		path := filepath.Clean(filepath.Join(filtered...))
		if path == "" || path == "." {
			return
		}
		if isSystemProfileDir(path) {
			return
		}
		for _, existing := range roots {
			if strings.EqualFold(existing, path) {
				return
			}
		}
		roots = append(roots, path)
	}

	add(envRoot)
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		add(exeDir, "tools", "change2fa")
		for dir := exeDir; dir != "" && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			add(dir, "tools", "change2fa")
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		add(cwd, "tools", "change2fa")
		for dir := cwd; dir != "" && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			add(dir, "tools", "change2fa")
		}
	}
	return roots
}

func isSystemProfileDir(path string) bool {
	normalized := strings.ToLower(filepath.ToSlash(path))
	return strings.Contains(normalized, "/systemprofile") ||
		strings.Contains(normalized, "/windows/system32/config/") ||
		strings.Contains(normalized, "/windows/syswow64/config/")
}

func defaultChange2FAVenvPython(root string) string {
	if runtime.GOOS == "windows" {
		bundled := filepath.Join(root, "python", "python.exe")
		if fileExists(bundled) {
			return bundled
		}
		return filepath.Join(root, ".venv", "Scripts", "python.exe")
	}
	bundled := filepath.Join(root, "python", "python")
	if fileExists(bundled) {
		return bundled
	}
	return filepath.Join(root, ".venv", "bin", "python")
}

func inferChange2FARootFromPython(python string) string {
	dir := filepath.Clean(filepath.Dir(python))
	base := strings.ToLower(filepath.Base(dir))
	if base == "scripts" || base == "bin" {
		venv := filepath.Dir(dir)
		if strings.EqualFold(filepath.Base(venv), ".venv") {
			return filepath.Dir(venv)
		}
		return venv
	}
	return filepath.Dir(python)
}

func change2FACommandEnv(python, root string, cfg change2FAExecConfig, timeout time.Duration) []string {
	if timeout <= 0 {
		timeout = change2FAPythonTimeoutS * time.Second
	}
	env := append(os.Environ(),
		"PYTHONUNBUFFERED=1",
		"PYTHONIOENCODING=utf-8",
		"PYTHONUTF8=1",
		"BROWSER_HEADLESS=true",
		"BROWSER_ENGINE=camoufox",
		"PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1",
		"CHANGE2FA_EMAIL="+cfg.Email,
		"CHANGE2FA_PASSWORD="+cfg.Password,
		"CHANGE2FA_SECRET="+cfg.Secret,
		"CHANGE2FA_TIMEOUT="+strconv.Itoa(int(timeout.Seconds())),
		"CHANGE2FA_PROXY="+cfg.Proxy,
		"WIN_PD_OVERRIDE_LOCAL_APPDATA="+filepath.Join(root, "runtime", "camoufox-cache"),
	)
	pythonHome := filepath.Join(root, "python")
	bundled := filepath.Join(pythonHome, "python.exe")
	if runtime.GOOS != "windows" {
		bundled = filepath.Join(pythonHome, "python")
	}
	if strings.EqualFold(filepath.Clean(python), filepath.Clean(bundled)) {
		env = append(env, "PYTHONHOME="+pythonHome)
	}
	return env
}

func lookupChange2FAPython() (string, error) {
	names := []string{"python3", "python"}
	if runtime.GOOS == "windows" {
		names = []string{"python.exe", "python3.exe", "py.exe"}
	}
	for _, name := range names {
		if resolved, err := exec.LookPath(name); err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("python not found on PATH")
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func uniqueExisting(paths []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(path))
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, path)
	}
	return out
}

type change2FAStartBody struct {
	Proxy string `json:"proxy"`
}

func parseChange2FAProxy(c *gin.Context) string {
	var body change2FAStartBody
	_ = c.ShouldBindJSON(&body)
	proxy := strings.TrimSpace(body.Proxy)
	if proxy == "" {
		proxy = strings.TrimSpace(c.Query("proxy"))
	}
	return normalizeChange2FAProxy(proxy)
}

func normalizeChange2FAProxy(proxy string) string {
	proxy = strings.TrimSpace(proxy)
	switch strings.ToLower(proxy) {
	case "", "__none__", "none", "direct", "off":
		return ""
	default:
		return proxy
	}
}

func maskChange2FAProxy(proxy string) string {
	proxy = strings.TrimSpace(proxy)
	if proxy == "" {
		return "直连"
	}
	scheme, rest, ok := strings.Cut(proxy, "://")
	if !ok {
		return proxy
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return proxy
	}
	userinfo := rest[:at]
	host := rest[at+1:]
	user, _, _ := strings.Cut(userinfo, ":")
	if user == "" {
		user = "*"
	}
	return scheme + "://" + user + ":****@" + host
}

func killChange2FAProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if runtime.GOOS == "windows" {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		return
	}
	_ = cmd.Process.Kill()
}

type errorReadCloser struct {
	err error
}

func errorReader(err error) io.ReadCloser {
	return &errorReadCloser{err: err}
}

func (r *errorReadCloser) Read([]byte) (int, error) {
	if r.err == nil {
		return 0, io.EOF
	}
	return 0, r.err
}

func (r *errorReadCloser) Close() error { return nil }
