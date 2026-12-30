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

// userHZ is the unit of the start time in /proc/<pid>/stat (USER_HZ, 100 on
// every mainstream Linux architecture).
const userHZ = 100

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
	info.start = btime.Add(time.Duration(st.startTicks) * time.Second / userHZ)
	return info, nil
}

// procStat holds the fields used from /proc/<pid>/stat.
type procStat struct {
	state      string
	session    int
	startTicks uint64 // start time in clock ticks since boot
}

// readProcStat parses /proc/<pid>/stat.
func readProcStat(pid int) (procStat, error) {
	var st procStat
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return st, err
	}
	// "pid (comm) state ppid pgrp session ... starttime ...": comm may
	// contain spaces and parentheses.
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return st, fmt.Errorf("unexpected /proc/%d/stat format", pid)
	}
	fields := strings.Fields(string(data[i+1:]))
	// fields[0] is field 3 (state); session is field 6, starttime field 22.
	if len(fields) < 20 {
		return st, fmt.Errorf("unexpected /proc/%d/stat format", pid)
	}
	st.state = fields[0]
	if st.session, err = strconv.Atoi(fields[3]); err != nil {
		return st, fmt.Errorf("unexpected /proc/%d/stat session: %w", pid, err)
	}
	if st.startTicks, err = strconv.ParseUint(fields[19], 10, 64); err != nil {
		return st, fmt.Errorf("unexpected /proc/%d/stat start time: %w", pid, err)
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
