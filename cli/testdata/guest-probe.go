// This program is compiled for both image platforms by TestGuestBuildAndPush.
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 1 {
		child := exec.Command("/probe", "child")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		check(child.Run())
		return
	}
	switch os.Args[1] {
	case "child":
		check(os.WriteFile("/verified", []byte(runtime.GOARCH), 0644))
	case "mount":
		check(os.Mkdir("/mnt", 0755))
		err := syscall.Mount("tmpfs", "/mnt", "tmpfs", 0, "")
		if err == syscall.EPERM {
			fmt.Println("denied")
			return
		}
		check(err)
		check(syscall.Unmount("/mnt", 0))
		fmt.Println("mounted")
	case "socket":
		for _, socket := range os.Args[2:] {
			c, err := net.DialTimeout("unix", socket, 5*time.Second)
			check(err)
			check(c.SetDeadline(time.Now().Add(10 * time.Second)))
			_, err = io.WriteString(c, "GET /containers/socket-test/json HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n")
			check(err)
			reply, err := io.ReadAll(c)
			check(err)
			c.Close()
			if !strings.HasPrefix(string(reply), "HTTP/1.1 200 ") || !strings.Contains(string(reply), `"Name":"/socket-test"`) {
				panic(string(reply))
			}
			fmt.Println(socket)
		}
	case "volume":
		check(os.WriteFile("/volume/from-guest", []byte("named"), 0644))
		check(os.WriteFile("/volume/bind/file", []byte("bind"), 0644))
		check(os.Symlink("/volume", "/alias"))
	case "mounts":
		data, err := os.ReadFile("/input")
		check(err)
		if os.WriteFile("/input", nil, 0644) == nil {
			panic("wrote to a read-only bind")
		}
		check(os.WriteFile("/work/"+runtime.GOARCH, data, 0644))
		fmt.Println(runtime.GOARCH, "stdout")
		fmt.Fprintln(os.Stderr, runtime.GOARCH, "stderr")
		os.Exit(23)
	case "echo-lines":
		// Each line as it comes, as a shell answers a command.
		input := bufio.NewScanner(os.Stdin)
		for input.Scan() {
			fmt.Println(input.Text())
		}
	case "keep":
		// What docker cp gave the container, and what each of its runs
		// added to a file of its own.
		data, err := os.ReadFile("/copied/hello")
		check(err)
		f, err := os.OpenFile("/kept", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		check(err)
		_, err = f.WriteString("run\n")
		check(err)
		check(f.Close())
		kept, err := os.ReadFile("/kept")
		check(err)
		fmt.Print(string(data), string(kept))
	case "echo-input":
		_, err := io.Copy(os.Stdout, os.Stdin)
		check(err)
		fmt.Fprint(os.Stderr, "separate stderr")
	case "tty":
		tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		check(err)
		tty.Close()
		fmt.Print("tty stdout")
		fmt.Fprint(os.Stderr, " and stderr")
	case "serve":
		// The ports are 8042 and 8043, or the two that follow. After
		// "stay" the server does not end when it has answered, but when it
		// is told to: as the container's first process, it gets no signal
		// it does not handle. A select of nothing would end it at once,
		// as Go finds that no goroutine is left to wake it.
		tcp, udp := "8042", "8043"
		if len(os.Args) >= 4 {
			tcp, udp = os.Args[2], os.Args[3]
		}
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
		serve(tcp, udp)
		if len(os.Args) == 5 && os.Args[4] == "stay" {
			<-stop
		}
	case "files":
		// What the container sees of its configs and secrets, none of which
		// it may change.
		for _, name := range os.Args[2:] {
			info, err := os.Stat(name)
			check(err)
			data, err := os.ReadFile(name)
			check(err)
			if os.WriteFile(name, nil, 0644) == nil {
				panic("wrote to " + name)
			}
			owner := info.Sys().(*syscall.Stat_t)
			fmt.Printf("%s %04o %d:%d %q\n", name, info.Mode().Perm(), owner.Uid, owner.Gid, data)
		}
	case "call":
		for _, address := range os.Args[2:] {
			call(address)
		}
	case "resources":
		// The CPUs that the container may run on, as nproc counts them,
		// and the memory that its kernel has, into a file if one is named.
		meminfo, err := os.ReadFile("/proc/meminfo")
		check(err)
		var memory int64
		_, err = fmt.Sscanf(string(meminfo), "MemTotal: %d kB", &memory)
		check(err)
		line := fmt.Sprintln(runtime.NumCPU(), "CPUs", memory, "kB")
		if len(os.Args) == 3 {
			check(os.WriteFile(os.Args[2], []byte(line), 0644))
		}
		fmt.Print(line)
	case "refused":
		// Nothing is at these addresses for the container.
		for _, address := range os.Args[2:] {
			conn, err := net.DialTimeout("tcp", address, 5*time.Second)
			if err == nil {
				conn.Close()
				panic("connected to " + address)
			}
			fmt.Println("refused at", address)
		}
	default:
		panic("unknown probe command")
	}
}

func serve(tcpPort, udpPort string) {
	tcp, err := net.Listen("tcp4", ":"+tcpPort)
	check(err)
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", ":"+udpPort)
	check(err)
	defer udp.Close()
	fmt.Println("listening")

	conn, err := tcp.Accept()
	check(err)
	var request [4]byte
	_, err = io.ReadFull(conn, request[:])
	check(err)
	if string(request[:]) != "ping" {
		panic("unexpected TCP payload")
	}
	_, err = conn.Write([]byte("pong"))
	check(err)
	check(conn.Close())

	n, addr, err := udp.ReadFrom(request[:])
	check(err)
	if string(request[:n]) != "ping" {
		panic("unexpected UDP payload")
	}
	_, err = udp.WriteTo([]byte("pong"), addr)
	check(err)
}

// call reaches the server of another container by its name, or one of the
// host: its TCP port, or its UDP port for an address that begins with udp/.
// Until that server listens, a connection is refused and a datagram has no
// answer.
func call(address string) {
	network, to := "tcp", address
	if rest, ok := strings.CutPrefix(address, "udp/"); ok {
		network, to = "udp", rest
	}
	var err error
	for range 100 {
		var conn net.Conn
		var reply [4]byte
		if conn, err = net.DialTimeout(network, to, 5*time.Second); err == nil {
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err = conn.Write([]byte("ping")); err == nil {
				_, err = io.ReadFull(conn, reply[:])
			}
			conn.Close()
		}
		if err == nil {
			fmt.Println(string(reply[:]), "from", address)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	check(err)
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
