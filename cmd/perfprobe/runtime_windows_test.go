package main

import "golang.org/x/sys/windows"

func init() {
	// GetProcessTimes returns durations in 100 ns units, not wall-clock FILETIMEs.
	matrixHz = 10_000_000
	matrixSample = func(pid int) usage {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		must(err)
		defer windows.CloseHandle(h)
		var started, exited, kernel, user windows.Filetime
		must(windows.GetProcessTimes(h, &started, &exited, &kernel, &user))
		ticks := func(t windows.Filetime) int64 {
			return int64(t.HighDateTime)<<32 | int64(t.LowDateTime)
		}
		return usage{Ticks: ticks(kernel) + ticks(user)}
	}
}
