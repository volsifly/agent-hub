// Package cliproc Linux 下 detached run 的进程身份、启动互斥与退出标记
// （对应 app/cli_processes.py：/proc 读取、flock、原子 JSON 写入、进程组终止）。
package cliproc

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// BootID 当前内核启动 id（跨重启识别旧进程）。
var BootID = func() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}()

// StopGrace SIGTERM 后等待 CLI 优雅收尾的时限（秒）。
const StopGrace = 5.0

// PInfo /proc/<pid>/stat 解析出的进程身份。
type PInfo struct {
	PID   int `json:"pid"`
	State string
	PPid  int `json:"ppid"`
	PGid  int `json:"pgid"`
	SID   int `json:"sid"`
	Start int
}

// Process 读取进程身份；pid<=1 或进程不存在返回 nil。
func Process(pid int) *PInfo {
	if pid <= 1 {
		return nil
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil
	}
	s := string(b)
	idx := strings.LastIndex(s, ")")
	if idx < 0 || idx+2 > len(s) {
		return nil
	}
	fields := strings.Fields(s[idx+2:])
	if len(fields) < 20 {
		return nil
	}
	start, _ := strconv.Atoi(fields[19])
	ppid, _ := strconv.Atoi(fields[1])
	pgid, _ := strconv.Atoi(fields[2])
	sid, _ := strconv.Atoi(fields[3])
	return &PInfo{PID: pid, State: fields[0], PPid: ppid, PGid: pgid, SID: sid, Start: start}
}

// Alive 进程是否活着（非僵尸/死亡态）。
func Alive(info *PInfo) bool {
	return info != nil && info.State != "Z" && info.State != "X" && info.State != "x"
}

// Processes 当前全部存活进程。
func Processes() []*PInfo {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []*PInfo
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if info := Process(pid); Alive(info) {
			out = append(out, info)
		}
	}
	return out
}

// MatchesRunner 校验 pid 的 cmdline 是否包含 runner 脚本与 meta 路径。
func MatchesRunner(pid int, metaPath, runner string) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	args := strings.Split(string(b), "\x00")
	return contains(args, runner) && contains(args, metaPath)
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// SessionMembers 同一会话（sid）内的全部进程（排除当前进程）。
func SessionMembers(identity *PInfo) []*PInfo {
	leader := Process(identity.SID)
	if leader != nil && leader.Start > identity.Start {
		// 会话 leader 的 PID 已被复用，该会话不再属于本次运行
		return nil
	}
	mine := os.Getpid()
	var out []*PInfo
	for _, p := range Processes() {
		if p.SID == identity.SID && p.PID != mine {
			out = append(out, p)
		}
	}
	return out
}

// FileLock 文件锁（flock；同一进程重复加锁放行，模拟 Python RLock 可重入语义）。
func FileLock(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// Artifact meta 路径 → 信号文件路径：<run>.meta.json + kind → <run>.<kind>。
func Artifact(metaPath, kind string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(metaPath, filepath.Ext(metaPath)), ".meta")
	return base + "." + kind
}

// ReadJSON 读 JSON 文件（缺失/损坏返回空 map）。
func ReadJSON(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// WriteJSON 原子写 JSON 文件（临时文件 + rename）。
func WriteJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// TerminateGroups 按当前已核验的会话成员发信号，等待全部活进程退出。
// gracefulPID 非零时先对其单独 SIGTERM（ACP 取消语义）。
// members 每次调用返回当前应处理的进程列表。
func TerminateGroups(members func() []*PInfo, gracefulPID int) bool {
	send := func(sig syscall.Signal) error {
		seen := map[int]bool{}
		var pgids []int
		for _, p := range members() {
			if !seen[p.PGid] {
				seen[p.PGid] = true
				pgids = append(pgids, p.PGid)
			}
		}
		for _, pgid := range pgids {
			if pgid == syscall.Getpgrp() || pgid <= 1 {
				return fmt.Errorf("拒绝向非隔离进程组 %d 发信号", pgid)
			}
			// killpg
			if err := syscall.Kill(-pgid, sig); err != nil && err != syscall.ESRCH {
				// 整组不存在时忽略
			}
			logf("pgid=%d signal=%v", pgid, sig)
		}
		return nil
	}
	if gracefulPID > 0 {
		for _, p := range members() {
			if p.PID == gracefulPID {
				_ = syscall.Kill(gracefulPID, syscall.SIGTERM)
				time.Sleep(200 * time.Millisecond)
				break
			}
		}
	}
	signals := []struct {
		sig   syscall.Signal
		grace time.Duration
	}{{syscall.SIGTERM, StopGrace * time.Second}, {syscall.SIGKILL, time.Second}}
	for _, s := range signals {
		if err := send(s.sig); err != nil {
			logf("终止失败: %v", err)
			return false
		}
		deadline := time.Now().Add(s.grace)
		for {
			m := members()
			if len(m) == 0 {
				return true
			}
			// 全是僵尸也视为已退出
			allZombie := true
			for _, p := range m {
				if Alive(p) {
					allZombie = false
					break
				}
			}
			if allZombie && len(m) > 0 {
				return true
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return len(members()) == 0
}

// StartDetached 以独立会话（setsid）启动 runner 进程并返回 PID。
// Go 子进程脱离调度员进程生命周期；由启动方 goroutine 负责 reap（防僵尸）。
func StartDetached(selfExe string, args []string, cwd string) (int, error) {
	return StartDetachedEnv(selfExe, args, cwd, nil)
}

func StartDetachedEnv(selfExe string, args []string, cwd string, env []string) (int, error) {
	cmd := exec.Command(selfExe, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Dir = cwd
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	// 只做 reap（防僵尸），不附带任何监督逻辑；调度员退出后由 init 收养
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[cli-processes] "+format+"\n", args...)
}
