package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fakeChange2FAExec(lines ...string) change2FAExecFunc {
	return func(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			for _, line := range lines {
				select {
				case <-ctx.Done():
					return
				default:
				}
				if _, err := io.WriteString(pw, line+"\n"); err != nil {
					return
				}
			}
		}()
		return pr, func() error { return nil }, func() { _ = pr.Close() }
	}
}

func importOne2FARecord(t *testing.T, r http.Handler) EmailRecord {
	t.Helper()
	body := `{"type":"2fa","content":"user@example.com----pw----JBSWY3DPEHPK3PXP"}`
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Len(t, imported.Data.Items, 1)
	return imported.Data.Items[0]
}

func TestChange2FAPersistsCheckpointSecretAndResult(t *testing.T) {
	restore := setChange2FAExecForTest(fakeChange2FAExec(
		`{"type":"log","message":"starting"}`,
		`{"type":"checkpoint","secret":"gezdgnbvgy3tqojqgezdgnbvgy3tqojq"}`,
		`{"type":"result","success":true,"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","account_state":"live","plan":"plus"}`,
	))
	defer restore()

	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	item := importOne2FARecord(t, r)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", nil)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	require.Contains(t, body, "event: checkpoint")
	require.Contains(t, body, "event: result")
	require.Contains(t, body, `"success":true`)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails/1", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var got struct {
		Data EmailRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", got.Data.TotpSecret)
	require.Equal(t, totpRunSuccess, got.Data.TotpRunStatus)
	require.Equal(t, "live", got.Data.TotpAccountState)
	require.Equal(t, "plus", got.Data.TotpPlan)
	require.NotNil(t, got.Data.TotpChangedAt)
	require.Equal(t, item.Email, got.Data.Email)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails/1/change-2fa/log", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var logResp struct {
		Data struct {
			Status  string             `json:"status"`
			Running bool               `json:"running"`
			Secret  string             `json:"secret"`
			Logs    []Change2FALogLine `json:"logs"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &logResp))
	require.Equal(t, totpRunSuccess, logResp.Data.Status)
	require.False(t, logResp.Data.Running)
	require.Equal(t, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", logResp.Data.Secret)
	require.NotEmpty(t, logResp.Data.Logs)
}

func TestChange2FARejectsNon2FARecords(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	body := `{"type":"microsoft","content":"a@example.com----pw----client----tok"}`
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestListMarksStaleTotpRunAsFailed(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	_ = importOne2FARecord(t, r)

	require.NoError(t, h.patchEmailRecord(context.Background(), 1, func(item *EmailRecord) {
		item.TotpRunStatus = totpRunRunning
	}))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=2fa", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Len(t, listed.Data.Items, 1)
	require.Equal(t, totpRunFailed, listed.Data.Items[0].TotpRunStatus)
	require.Equal(t, "更换 2FA 任务中断", listed.Data.Items[0].TotpError)
}

func gatedChange2FAExec(started chan struct{}, release <-chan struct{}, before, after []string) change2FAExecFunc {
	return func(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			for _, line := range before {
				if _, err := io.WriteString(pw, line+"\n"); err != nil {
					return
				}
			}
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			for _, line := range after {
				if _, err := io.WriteString(pw, line+"\n"); err != nil {
					return
				}
			}
		}()
		return pr, func() error { return nil }, func() { _ = pr.Close() }
	}
}

func TestChange2FAClientDisconnectKeepsJobRunning(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	restore := setChange2FAExecForTest(gatedChange2FAExec(
		started,
		release,
		[]string{`{"type":"log","message":"still running"}`},
		[]string{`{"type":"result","success":true,"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","account_state":"live","plan":"plus"}`},
	))
	defer restore()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if loadChange2FAJob(1) == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		change2FAActive.Delete(int64(1))
	})

	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	_ = importOne2FARecord(t, r)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(w, req)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("change 2FA job did not start")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		status := fetchEmailRecord(t, r, 1).TotpRunStatus
		if status == totpRunRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected running status before disconnect, got %q", status)
		}
		time.Sleep(40 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler did not return after client disconnect")
	}

	rec := fetchEmailRecord(t, r, 1)
	require.Equal(t, totpRunRunning, rec.TotpRunStatus)

	logW := httptest.NewRecorder()
	r.ServeHTTP(logW, httptest.NewRequest(http.MethodGet, "/emails/1/change-2fa/log", nil))
	require.Equal(t, http.StatusOK, logW.Code)
	var logResp struct {
		Data struct {
			Running bool               `json:"running"`
			Logs    []Change2FALogLine `json:"logs"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(logW.Body.Bytes(), &logResp))
	require.True(t, logResp.Data.Running)
	require.NotEmpty(t, logResp.Data.Logs)

	close(release)
	deadline = time.Now().Add(3 * time.Second)
	for {
		rec = fetchEmailRecord(t, r, 1)
		if rec.TotpRunStatus == totpRunSuccess {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected success after background job finished, got %q %q", rec.TotpRunStatus, rec.TotpError)
		}
		time.Sleep(40 * time.Millisecond)
	}
	require.Equal(t, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", rec.TotpSecret)
}

func fetchEmailRecord(t *testing.T, r http.Handler, id int64) EmailRecord {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails/"+strconv.FormatInt(id, 10), nil))
	require.Equal(t, http.StatusOK, w.Code)
	var got struct {
		Data EmailRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	return got.Data
}

func TestResolveChange2FAPythonUsesEnvRoot(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "change2fa_job.py")
	require.NoError(t, os.WriteFile(script, []byte("# test\n"), 0o644))
	python := filepath.Join(root, "python-bin")
	if runtime.GOOS == "windows" {
		python = filepath.Join(root, "python.exe")
	}
	require.NoError(t, os.WriteFile(python, []byte(""), 0o755))

	t.Setenv("CHANGE2FA_ROOT", root)
	t.Setenv("CHANGE2FA_PYTHON", python)
	gotPython, gotRoot, err := resolveChange2FAPython()
	require.NoError(t, err)
	require.Equal(t, python, gotPython)
	require.Equal(t, root, gotRoot)
}

func TestChange2FAPassesProxyToExec(t *testing.T) {
	var got change2FAExecConfig
	restore := setChange2FAExecForTest(func(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
		got = cfg
		return fakeChange2FAExec(
			`{"type":"result","success":true,"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ","account_state":"live","plan":"plus"}`,
		)(ctx, cfg)
	})
	defer restore()

	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	_ = importOne2FARecord(t, r)

	req := httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", strings.NewReader(`{"proxy":"http://user:pass@127.0.0.1:8080"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "http://user:pass@127.0.0.1:8080", got.Proxy)
	require.Contains(t, w.Body.String(), `"success":true`)
}

func TestChange2FANoneProxyClearsExecProxy(t *testing.T) {
	var got change2FAExecConfig
	restore := setChange2FAExecForTest(func(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
		got = cfg
		return fakeChange2FAExec(
			`{"type":"result","success":true,"secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"}`,
		)(ctx, cfg)
	})
	defer restore()

	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	_ = importOne2FARecord(t, r)

	req := httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", strings.NewReader(`{"proxy":"__none__"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, got.Proxy)
}

func TestChange2FACommandEnvIncludesProxy(t *testing.T) {
	env := change2FACommandEnv("python", t.TempDir(), change2FAExecConfig{
		Email:    "a@example.com",
		Password: "pw",
		Secret:   "sec",
		Proxy:    "http://user:pass@127.0.0.1:8080",
	}, time.Second)
	require.Contains(t, env, "CHANGE2FA_PROXY=http://user:pass@127.0.0.1:8080")
}

func TestMaskChange2FAProxy(t *testing.T) {
	require.Equal(t, "直连", maskChange2FAProxy(""))
	require.Equal(t, "http://user:****@127.0.0.1:8080", maskChange2FAProxy("http://user:pass@127.0.0.1:8080"))
	require.Equal(t, "socks5://127.0.0.1:1080", maskChange2FAProxy("socks5://127.0.0.1:1080"))
}

func TestChange2FACancelStopsGatedJob(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	killed := make(chan struct{}, 1)
	restore := setChange2FAExecForTest(func(ctx context.Context, cfg change2FAExecConfig) (io.ReadCloser, func() error, func()) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			if _, err := io.WriteString(pw, `{"type":"checkpoint","secret":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"}`+"\n"); err != nil {
				return
			}
			if _, err := io.WriteString(pw, `{"type":"log","message":"still running"}`+"\n"); err != nil {
				return
			}
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}()
		return pr, func() error { return nil }, func() {
			select {
			case killed <- struct{}{}:
			default:
			}
			_ = pr.Close()
		}
	})
	defer restore()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		change2FAActive.Delete(int64(1))
	})

	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	_ = importOne2FARecord(t, r)

	req := httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa", nil)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(w, req)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("change 2FA job did not start")
	}

	cancelW := httptest.NewRecorder()
	r.ServeHTTP(cancelW, httptest.NewRequest(http.MethodPost, "/emails/1/change-2fa/cancel", nil))
	require.Equal(t, http.StatusOK, cancelW.Code)

	select {
	case <-killed:
	case <-time.After(3 * time.Second):
		t.Fatal("change 2FA process was not killed")
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler did not return after cancel")
	}

	deadline := time.Now().Add(3 * time.Second)
	var rec EmailRecord
	for {
		rec = fetchEmailRecord(t, r, 1)
		if rec.TotpRunStatus == totpRunFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected failed after cancel, got %q %q", rec.TotpRunStatus, rec.TotpError)
		}
		time.Sleep(40 * time.Millisecond)
	}
	require.Equal(t, "更换 2FA 已中断", rec.TotpError)
	require.Equal(t, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", rec.TotpSecret)
}

func TestResolveChange2FAPythonSkipsSystemProfile(t *testing.T) {
	require.True(t, isSystemProfileDir(`C:\Windows\system32\config\systemprofile`))
	require.True(t, isSystemProfileDir(`/Windows/System32/config/systemprofile`))
	require.False(t, isSystemProfileDir(`C:\Users\Administrator`))
}

func TestInferChange2FARootFromPython(t *testing.T) {
	python := filepath.Join("C:", "Users", "Administrator", "Desktop", "2fachange", "Change-2fa-Password-GPT-Auto", ".venv", "Scripts", "python.exe")
	if runtime.GOOS != "windows" {
		python = "/home/user/Desktop/2fachange/Change-2fa-Password-GPT-Auto/.venv/bin/python"
	}
	got := inferChange2FARootFromPython(python)
	require.Equal(t, filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(python)))), got)
}

func TestChange2FARootCandidatesUsesBundledToolsNotDesktop(t *testing.T) {
	t.Setenv("CHANGE2FA_ROOT", "")
	roots := change2FARootCandidates("")
	for _, root := range roots {
		require.False(t, isSystemProfileDir(root), root)
		lower := strings.ToLower(filepath.ToSlash(root))
		require.NotContains(t, lower, "/desktop/2fachange/")
		require.NotContains(t, lower, "/2fachange/change-2fa-password-gpt-auto")
	}
	require.NotEmpty(t, roots)
	foundBundled := false
	for _, root := range roots {
		if strings.EqualFold(filepath.Base(root), "change2fa") && strings.EqualFold(filepath.Base(filepath.Dir(root)), "tools") {
			foundBundled = true
			break
		}
	}
	require.True(t, foundBundled, "expected exe-adjacent tools/change2fa candidate, got %#v", roots)
}

func TestDefaultChange2FAVenvPythonPrefersBundledInterpreter(t *testing.T) {
	root := t.TempDir()
	bundledDir := filepath.Join(root, "python")
	require.NoError(t, os.MkdirAll(bundledDir, 0o755))
	bundled := filepath.Join(bundledDir, "python.exe")
	if runtime.GOOS != "windows" {
		bundled = filepath.Join(bundledDir, "python")
	}
	require.NoError(t, os.WriteFile(bundled, []byte(""), 0o755))
	require.Equal(t, bundled, defaultChange2FAVenvPython(root))
}

func TestResolveChange2FAPythonUsesBundledToolsRoot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "change2fa_job.py"), []byte("# test\n"), 0o644))
	pythonDir := filepath.Join(root, "python")
	require.NoError(t, os.MkdirAll(pythonDir, 0o755))
	python := filepath.Join(pythonDir, "python.exe")
	if runtime.GOOS != "windows" {
		python = filepath.Join(pythonDir, "python")
	}
	require.NoError(t, os.WriteFile(python, []byte(""), 0o755))

	t.Setenv("CHANGE2FA_ROOT", root)
	t.Setenv("CHANGE2FA_PYTHON", "")
	gotPython, gotRoot, err := resolveChange2FAPython()
	require.NoError(t, err)
	require.Equal(t, python, gotPython)
	require.Equal(t, root, gotRoot)
}
