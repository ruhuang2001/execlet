package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/ruhuang2001/execlet/internal/guestprotocol"
	"golang.org/x/sys/unix"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("missing guest subcommand")
	}
	switch args[0] {
	case "identity":
		identity, err := processIdentity()
		if err != nil {
			return err
		}
		return json.MarshalWrite(os.Stdout, identity)
	case "daemon":
		f := flag.NewFlagSet("daemon", flag.ContinueOnError)
		path := f.String("socket", protocol.Socket, "control socket")
		inherit := f.Bool("inherit-identity", false, "use the image's default root identity")
		filtered := f.Bool("filtered", false, "start loopback proxy")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		runtime.GOMAXPROCS(1)
		id, err := initialIdentity(*inherit)
		if err != nil {
			return err
		}
		if *filtered {
			if err := startProxyListener(); err != nil {
				return err
			}
		}
		return serve(*path, id)
	case "verify-volume-mounts":
		return verifyVolumeMounts(args[1:])
	case "transfer":
		return transfer(args[1:])
	case "proxy-accept":
		return proxyAccept()
	case "probe", "connect":
		runtime.GOMAXPROCS(1)
		c, err := (&net.Dialer{}).DialContext(context.Background(), "unix", protocol.Socket)
		if err != nil {
			if args[0] == "probe" && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
				_, err = io.WriteString(os.Stdout, "missing")
			}
			return err
		}
		defer func() { _ = c.Close() }()
		if args[0] == "probe" {
			_, err = io.WriteString(os.Stdout, "available")
			return err
		}
		go func() { _, _ = io.Copy(c, os.Stdin); _ = c.(*net.UnixConn).CloseWrite() }()
		_, err = io.Copy(os.Stdout, c)
		return err
	case "run":
		if len(args) < 3 {
			return errors.New("missing workload command")
		}
		if err := os.Chdir(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "execlet: cwd:", err)
			os.Exit(126)
		}
		file, err := exec.LookPath(args[2])
		if err == nil {
			err = syscall.Exec(file, args[2:], os.Environ())
		}
		fmt.Fprintln(os.Stderr, "execlet: exec:", err)
		os.Exit(127)
	}
	return errors.New("unknown guest subcommand")
}

func processIdentity() (protocol.Identity, error) {
	groups, err := os.Getgroups()
	if err != nil {
		return protocol.Identity{}, err
	}
	identity := protocol.Identity{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Home: os.Getenv("HOME")}
	identity.Dir, err = os.Getwd()
	if err != nil {
		return protocol.Identity{}, err
	}
	for _, group := range groups {
		identity.Groups = append(identity.Groups, uint32(group))
	}
	return identity, nil
}

func controlPipe(f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "control"), nil
}

func initialIdentity(inherit bool) (protocol.Identity, error) {
	kind, raw, err := protocol.Read(os.Stdin)
	if err != nil {
		return protocol.Identity{}, err
	}
	var req protocol.Request
	if err := json.Unmarshal(raw, &req); err != nil || kind != 'H' || req.Op != "init" {
		return protocol.Identity{}, errors.New("expected guest initialization")
	}
	if inherit && req.Identity == nil && os.Getuid() == 0 {
		return processIdentity()
	}
	if inherit || req.Identity == nil || req.Identity.Dir == "" {
		return protocol.Identity{}, errors.New("invalid workload identity")
	}
	return *req.Identity, nil
}

func hello() protocol.Result {
	return protocol.Result{Version: protocol.Version, Recoverable: true, ExecControl: true, NativeExec: true}
}

func serve(path string, identity protocol.Identity) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	socket, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { _ = socket.Close() }()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	reply := hello()
	for _, name := range []string{dir, path} {
		entry, err := stat(name)
		if err != nil {
			return err
		}
		reply.ControlFiles = append(reply.ControlFiles, entry)
	}
	in, err := controlPipe(os.Stdin)
	if err != nil {
		return err
	}
	out, err := controlPipe(os.Stdout)
	if err != nil {
		_ = in.Close()
		return err
	}
	if err := protocol.Write(out, 'h', reply); err != nil {
		_ = in.Close()
		_ = out.Close()
		return err
	}
	s := &server{identity: identity, jobs: make(map[string]*job)}
	go func() {
		defer func() { _ = in.Close() }()
		defer func() { _ = out.Close() }()
		s.handle(in, out)
	}()
	for {
		c, err := socket.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer func() { _ = c.Close() }()
			s.handle(c, c)
		}()
	}
}

func (s *server) handle(r io.Reader, w io.Writer) {
	for {
		kind, raw, err := protocol.ReadRequest(r)
		if err != nil {
			return
		}
		var req protocol.Request
		if err = json.Unmarshal(raw, &req); err != nil {
			return
		}
		var value any
		switch kind {
		case 'H':
			value = hello()
		case 'D':
			value, err = s.execControl(req)
		case 'S':
			value, err = stat(req.Path)
		case 'L':
			entries, listErr := list(req.Path, req.After, req.Limit)
			if listErr == nil && req.Op == "frames" {
				if writeListFrames(w, entries, false) != nil {
					return
				}
				continue
			}
			value, err = entries, listErr
		case 'C', 'K', 'P':
			value, err = s.dispatch(kind, req)
		default:
			return
		}
		if err != nil {
			reply, ok := errors.AsType[*protocol.Error](err)
			if !ok {
				reply = &protocol.Error{Code: "backend_error", Message: err.Error()}
				if errors.Is(err, os.ErrNotExist) {
					reply.Code = "not_found"
				}
			}
			if protocol.Write(w, 'e', reply) != nil {
				return
			}
		} else if protocol.Write(w, protocol.ResponseType(kind), value) != nil {
			return
		}
	}
}
