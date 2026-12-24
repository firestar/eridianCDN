// Command portprobe is the port 53 helper of the real systemd package test
// harness (card D5, scripts/test-packages/systemd/host-test.sh). Built
// statically and run as the eridian.service ExecStart (a drop-in keeps
// every other line of the unit), it proves that the packaged unit lets
// user eridian bind UDP and TCP 53 under NoNewPrivileges and the syscall
// filter, with no capability but CAP_NET_BIND_SERVICE. Never shipped.
//
//	portprobe serve <listen>        bind UDP+TCP, print identity, answer REFUSED until killed
//	portprobe query <udp|tcp> <addr> ask for the SOA of "."; exit 0 on any answer
//	portprobe hold <listen>         bind UDP+TCP and wait (stands in for systemd-resolved)
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"eridian/internal/dnsports"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: portprobe serve|hold <listen> | query <udp|tcp> <addr>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve", "hold":
		serve(os.Args[2], os.Args[1] == "serve")
	case "query":
		if len(os.Args) < 4 {
			os.Exit(2)
		}
		a, err := dnsports.Query(context.Background(), os.Args[2], os.Args[3], ".", 3*time.Second)
		if err != nil {
			fmt.Println("no answer:", err)
			os.Exit(1)
		}
		fmt.Println("answer", dnsports.RCodeName(a.RCode))
	default:
		os.Exit(2)
	}
}

func serve(listen string, answer bool) {
	pc, err := net.ListenPacket("udp", listen)
	if err != nil {
		fail("udp", listen, err)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fail("tcp", listen, err)
	}
	fmt.Printf("listening udp %s tcp %s uid %d\n", pc.LocalAddr(), ln.Addr(), os.Getuid())
	if f, err := os.Open("/proc/self/status"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			l := sc.Text()
			for _, k := range []string{"CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:", "NoNewPrivs:", "Seccomp:"} {
				if strings.HasPrefix(l, k) {
					fmt.Println(strings.Join(strings.Fields(l), " "))
				}
			}
		}
		f.Close()
	}
	if answer {
		go func() {
			buf := make([]byte, 512)
			for {
				n, from, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				if n >= 12 {
					_, _ = pc.WriteTo(refused(buf[:n]), from)
				}
			}
		}()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					_ = c.SetDeadline(time.Now().Add(5 * time.Second))
					var l [2]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					q := make([]byte, binary.BigEndian.Uint16(l[:]))
					if _, err := io.ReadFull(c, q); err != nil || len(q) < 12 {
						return
					}
					a := refused(q)
					_, _ = c.Write(append([]byte{byte(len(a) >> 8), byte(len(a))}, a...))
				}()
			}
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
}

// refused answers q with its header and question, QR set, RCODE REFUSED.
func refused(q []byte) []byte {
	a := append([]byte(nil), q...)
	a[2] |= 0x80
	a[3] = (a[3] & 0xf0) | 5
	binary.BigEndian.PutUint16(a[6:], 0)
	binary.BigEndian.PutUint16(a[8:], 0)
	binary.BigEndian.PutUint16(a[10:], 0)
	return a
}

func fail(network, listen string, err error) {
	port, _ := strconv.Atoi(listen[strings.LastIndex(listen, ":")+1:])
	fmt.Fprintln(os.Stderr, dnsports.BindError(network, listen, err, dnsports.Holders(port)...))
	os.Exit(3)
}
