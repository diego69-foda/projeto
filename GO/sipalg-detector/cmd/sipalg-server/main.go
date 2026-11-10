// sipalg-server: servidor de apoio do detector de SIP ALG.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"sipalg-detector/internal/server"
)

func main() {
	listen := flag.String("listen", "0.0.0.0", "IP onde escutar")
	ports := flag.String("ports", "5060,15060", "portas UDP separadas por vírgula")
	advertise := flag.String("advertise", "", "IP IPv4 anunciado em Contact/SDP da resposta (opcional)")
	verbose := flag.Bool("v", false, "log de cada pacote atendido")
	flag.Parse()

	ip := net.ParseIP(*listen)
	if ip == nil || ip.To4() == nil {
		fatal("-listen deve ser um IPv4 válido: %q", *listen)
	}
	if *advertise != "" && net.ParseIP(*advertise).To4() == nil {
		fatal("-advertise deve ser um IPv4 válido: %q", *advertise)
	}

	var conns []*net.UDPConn
	var tcpLns []*net.TCPListener
	for _, s := range strings.Split(*ports, ",") {
		p, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || p < 1 || p > 65535 {
			fatal("porta inválida: %q", s)
		}
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: p})
		if err != nil {
			fatal("não foi possível escutar (UDP) em %s:%d: %v", ip, p, err)
		}
		conns = append(conns, c)
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip, Port: p})
		if err != nil {
			fatal("não foi possível escutar (TCP) em %s:%d: %v", ip, p, err)
		}
		tcpLns = append(tcpLns, ln)
	}

	cfg := server.Config{Advertise: *advertise}
	if *verbose {
		cfg.Logf = log.Printf
	}
	h := server.NewHandler(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	for _, c := range conns {
		fmt.Printf("escutando (UDP) em %s\n", c.LocalAddr())
		wg.Add(1)
		go func() {
			defer wg.Done()
			server.Serve(ctx, c, h)
		}()
	}
	for _, ln := range tcpLns {
		fmt.Printf("escutando (TCP) em %s\n", ln.Addr())
		wg.Add(1)
		go func() {
			defer wg.Done()
			server.ServeTCP(ctx, ln, h)
		}()
	}
	wg.Wait()
	fmt.Println("encerrado")
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "erro: "+format+"\n", a...)
	os.Exit(1)
}
