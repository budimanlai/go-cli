//go:build linux

package gocli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processAlive reports whether pid names a live process. Zombies (exited but
// not yet reaped) count as dead. A process of another user counts as alive.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false
	}
	if st, err := readProcStat(pid); err == nil && (st.state == "Z" || st.state == "X") {
		return false
	}
	return true
}

// readProcInfo reads argv[0], the executable and the start time of pid from
// /proc. The executable may be unreadable for another user's process.
func readProcInfo(pid int) (procInfo, error) {
	info := procInfo{pid: pid}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		info.exe = strings.TrimSuffix(exe, " (deleted)") // binary replaced in place
	}
	if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		info.argv0 = string(bytes.SplitN(cmdline, []byte{0}, 2)[0])
	}
	st, err := readProcStat(pid)
	if err != nil {
		return info, err
	}
	info.sid = st.session
	btime, err := bootTime()
	if err != nil {
		return info, err
	}
	info.start = procStartTime(btime, st.startTicks)
	return info, nil
}

// readProcStat parses /proc/<pid>/stat.
func readProcStat(pid int) (procStat, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procStat{}, err
	}
	st, err := parseProcStat(data)
	if err != nil {
		return st, fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	return st, nil
}

// bootTime reads the boot time from /proc/stat.
func bootTime() (time.Time, error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			sec, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, errors.New("btime not found in /proc/stat")
}
