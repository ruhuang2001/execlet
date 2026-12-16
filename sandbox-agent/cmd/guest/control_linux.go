package main

import (
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/ruhuang2001/execlet/internal/guestprotocol"
	"golang.org/x/sys/unix"
)

func (s *server) execControl(req protocol.Request) (any, error) {
	switch req.Op {
	case "oom":
		data, err := os.ReadFile("/sys/fs/cgroup/memory.events")
		if err != nil {
			return os.ReadFile("/sys/fs/cgroup/memory/memory.oom_control")
		}
		return data, nil
	case "limits":
		var fields []string
		for _, name := range []string{"memory.max", "memory.swap.max", "pids.max", "cpu.max"} {
			data, err := os.ReadFile("/sys/fs/cgroup/" + name)
			if err != nil {
				return nil, err
			}
			fields = append(fields, strings.Fields(string(data))...)
		}
		interfaces, err := os.ReadDir("/sys/class/net")
		if err != nil {
			return nil, err
		}
		for _, iface := range interfaces {
			fields = append(fields, iface.Name())
		}
		return fields, nil
	case "cleanup":
		err := s.removePID(req.ID)
		return err == nil, err
	}
	return nil, errors.New("unknown execution control operation")
}

func (s *server) removePID(name string) error {
	seq, nonce, _ := strings.Cut(name, "-")
	if _, err := strconv.ParseUint(seq, 10, 64); err != nil || len(nonce) != 12 {
		return errors.New("invalid PID file name")
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return err
	}
	dir := "/run/execlet"
	if s.identity.UID != 0 {
		dir, name = "/tmp", ".execlet-"+name
	}
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Uid != s.identity.UID || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("unexpected PID file ownership or type")
	}
	return unix.Unlinkat(fd, name, 0)
}
