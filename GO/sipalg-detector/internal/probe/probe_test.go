package probe

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sipalg-detector/internal/analyze"
	"sipalg-detector/internal/server"
	"sipalg-detector/internal/sipmsg"
)

const fakePublicIP = "203.0.113.9"

// fakeALG é um proxy UDP em loopback que simula um roteador com SIP ALG.
type fakeALG struct {
	front    *net.UDPConn // lado do cliente
	back     *net.UDPConn // lado do servidor
	outbound bool         // reescreve cliente -> servidor
	inbound  bool         // reescreve servidor -> cliente
	drop     bool         // descarta tudo

	mu     sync.Mutex
	client *net.UDPAddr
}

func newFakeALG(t *testing.T, serverAddr *net.UDPAddr, outbound, inbound, drop bool) *fakeALG {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	back, err := net.DialUDP("udp4", nil, serverAddr)
	if err != nil {
		t.Fatal(err)
	}
	a := &fakeALG{front: front, back: back, outbound: outbound, inbound: inbound, drop: drop}
	t.Cleanup(func() { front.Close(); back.Close() })

	go func() { // cliente -> servidor
		buf := make([]byte, 4096)
		for {
			n, from, err := front.ReadFromUDP(buf)
			if err != nil {
				return
			}
			a.mu.Lock()
			a.client = from
			a.mu.Unlock()
			if a.drop {
				continue
			}
			data := append([]byte(nil), buf[:n]...)
			if a.outbound {
				data = rewrite(data, true)
			}
			back.Write(data)
		}
	}()
	go func() { // servidor -> cliente
		buf := make([]byte, 4096)
		for {
			n, err := back.Read(buf)
			if err != nil {
				return
			}
			a.mu.Lock()
			c := a.client
			a.mu.Unlock()
			data := append([]byte(nil), buf[:n]...)
			if a.inbound {
				data = rewrite(data, false)
			}
			if c != nil {
				front.WriteToUDP(data, c)
			}
		}
	}()
	return a
}

func (a *fakeALG) port() int { return a.front.LocalAddr().(*net.UDPAddr).Port }

// rewrite faz o que um ALG faz: troca o IP privado por um "público" em Via/Contact/SDP e ajusta o Content-Length.
func rewrite(data []byte, withSDP bool) []byte {
	m, err := sipmsg.Parse(data)
	if err != nil {
		return data
	}
	for i, h := range m.Headers {
		switch sipmsg.Canon(h.Name) {
		case "via", "contact":
			m.Headers[i].Value = strings.ReplaceAll(h.Value, "127.0.0.1", fakePublicIP)
		}
	}
	if withSDP && strings.HasPrefix(m.Body, "v=") {
		m.Body = strings.ReplaceAll(m.Body, "127.0.0.1", fakePublicIP)
		if i := strings.Index(m.Body, "m=audio "); i >= 0 {
			rest := m.Body[i+8:]
			end := strings.IndexByte(rest, ' ')
			if p, err := strconv.Atoi(rest[:end]); err == nil {
				m.Body = m.Body[:i+8] + strconv.Itoa(p+1) + rest[end:]
			}
		}
	}
	for i, h := range m.Headers {
		if sipmsg.Canon(h.Name) == "content-length" {
			m.Headers[i].Value = strconv.Itoa(len(m.Body))
		}
	}
	return m.Bytes()
}

// startServer sobe um servidor real em loopback numa porta efêmera.
func startServer(t *testing.T, h *server.Handler) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { server.Serve(ctx, conn, h); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return conn.LocalAddr().(*net.UDPAddr)
}

func run(t *testing.T, sip, ctl *fakeALG) *analyze.Report {
	t.Helper()
	r, err := Run(Config{
		Host: "127.0.0.1", Port: sip.port(), ControlPort: ctl.port(),
		Timeout: 200 * time.Millisecond, Retries: 0, Repeat: 1, Version: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func kinds(p analyze.PortResult, dir analyze.Direction) map[analyze.Kind]bool {
	m := map[analyze.Kind]bool{}
	for _, tr := range p.Tests {
		for _, f := range tr.Findings {
			if f.Direction == dir {
				m[f.Kind] = true
			}
		}
	}
	return m
}

func setup(t *testing.T, advertise string, sipOut, sipIn, sipDrop, ctlOut, ctlIn, ctlDrop bool) (*fakeALG, *fakeALG) {
	h := server.NewHandler(server.Config{Advertise: advertise})
	sipSrv, ctlSrv := startServer(t, h), startServer(t, h)
	return newFakeALG(t, sipSrv, sipOut, sipIn, sipDrop), newFakeALG(t, ctlSrv, ctlOut, ctlIn, ctlDrop)
}

func scenario(t *testing.T, advertise string, sipOut, sipIn, sipDrop, ctlOut, ctlIn, ctlDrop bool) *analyze.Report {
	sip, ctl := setup(t, advertise, sipOut, sipIn, sipDrop, ctlOut, ctlIn, ctlDrop)
	return run(t, sip, ctl)
}

func TestCleanPath(t *testing.T) {
	r := scenario(t, "", false, false, false, false, false, false)
	if r.Verdict != analyze.Clean || r.ExitCode != 0 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	for _, p := range []analyze.PortResult{r.SIP, r.Control} {
		if len(p.Tests) != 3 { // REGISTER, INVITE, 1 repetição
			t.Errorf("%s: %d testes", p.Name, len(p.Tests))
		}
		for _, tr := range p.Tests {
			if !tr.Responded || !tr.Identical || len(tr.Findings) != 0 {
				t.Errorf("%s/%s: %+v", p.Name, tr.Name, tr)
			}
		}
		if p.NAT == nil || p.Local == "" {
			t.Errorf("%s: sem NAT/local", p.Name)
		}
	}
}

func TestALGOnlyOnSIPPort(t *testing.T) {
	r := scenario(t, "", true, false, false, false, false, false)
	if testing.Verbose() {
		r.WriteHuman(os.Stdout, true)
	}
	if r.Verdict != analyze.ALGDetected || r.ExitCode != 1 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	got := kinds(r.SIP, analyze.Outbound)
	for _, k := range []analyze.Kind{analyze.ViaSentByChanged, analyze.ContactChanged,
		analyze.SDPConnAddrChanged, analyze.SDPOriginAddrChanged, analyze.SDPMediaPortChanged} {
		if !got[k] {
			t.Errorf("faltou finding %s na porta SIP: %v", k, got)
		}
	}
	if len(kinds(r.SIP, analyze.Inbound)) != 0 {
		t.Errorf("mangling só na ida não deveria gerar findings inbound: %v", kinds(r.SIP, analyze.Inbound))
	}
	for _, tr := range r.Control.Tests {
		if len(tr.Findings) != 0 {
			t.Errorf("controle deveria estar limpo: %v", tr.Findings)
		}
	}
	// Um IP reescrito = poucos findings, nada de centenas.
	for _, tr := range r.SIP.Tests {
		if len(tr.Findings) > 6 {
			t.Errorf("%s: %d findings (inflado)", tr.Name, len(tr.Findings))
		}
	}
}

func TestALGOnReturnPathOnly(t *testing.T) {
	r := scenario(t, "", false, true, false, false, false, false)
	if r.Verdict != analyze.ALGDetected {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	if len(kinds(r.SIP, analyze.Outbound)) != 0 || !kinds(r.SIP, analyze.Inbound)[analyze.ViaSentByChanged] {
		t.Errorf("deveria ser só inbound: out=%v in=%v", kinds(r.SIP, analyze.Outbound), kinds(r.SIP, analyze.Inbound))
	}
}

func TestCleanPathWithAdvertise(t *testing.T) {
	if r := scenario(t, "127.0.0.1", false, false, false, false, false, false); r.Verdict != analyze.Clean {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
}

func TestInboundContactRewriteBreaksSDPCoherence(t *testing.T) {
	// Com -advertise a resposta ao INVITE traz Contact e SDP; se só o Contact é reescrito na volta, c= diverge.
	r := scenario(t, "127.0.0.1", false, true, false, false, false, false)
	if r.Verdict != analyze.ALGDetected {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	if !kinds(r.SIP, analyze.Inbound)[analyze.SDPConnAddrChanged] {
		t.Errorf("faltou SDPConnAddrChanged inbound: %v", kinds(r.SIP, analyze.Inbound))
	}
}

func TestALGOnAllPorts(t *testing.T) {
	r := scenario(t, "", true, false, false, true, false, false)
	if r.Verdict != analyze.ALGDetectedAllPorts || r.ExitCode != 1 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
}

func TestSIPPortDropped(t *testing.T) {
	r := scenario(t, "", false, false, true, false, false, false)
	if r.Verdict != analyze.Suspect || r.ExitCode != 2 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	for _, tr := range r.SIP.Tests {
		if tr.Responded || len(tr.Findings) != 0 {
			t.Errorf("timeout não é finding de ALG: %+v", tr)
		}
	}
}

func TestEverythingDropped(t *testing.T) {
	r := scenario(t, "", false, false, true, false, false, true)
	if r.Verdict != analyze.Inconclusive || r.ExitCode != 2 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
}

func TestSamePortRejected(t *testing.T) {
	if _, err := Run(Config{Host: "127.0.0.1", Port: 5060, ControlPort: 5060}); err == nil {
		t.Error("esperava erro para portas iguais")
	}
}

func TestIgnoresStaleAndForeignDatagrams(t *testing.T) {
	// Servidor falso que antes da resposta correta manda lixo e uma resposta de outro Call-ID.
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	h := server.NewHandler(server.Config{})
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := srv.ReadFromUDP(buf)
			if err != nil {
				return
			}
			stale := params().BuildRegister() // outro Call-ID
			stale.StartLine = "SIP/2.0 200 OK"
			srv.WriteToUDP([]byte("lixo"), from)
			srv.WriteToUDP(stale.Bytes(), from)
			srv.WriteToUDP(h.Respond(buf[:n], from, 1, time.Now()), from)
		}
	}()
	conn, _ := net.DialUDP("udp4", nil, srv.LocalAddr().(*net.UDPAddr))
	defer conn.Close()
	local := conn.LocalAddr().(*net.UDPAddr)
	p := sipmsg.Params{LocalIP: local.IP.String(), LocalPort: local.Port, Domain: "127.0.0.1", Version: "test"}
	tr := exchange(conn, Config{Timeout: time.Second}, "REGISTER", p.BuildRegister())
	if !tr.Responded || !tr.Identical || len(tr.Findings) != 0 {
		t.Errorf("%+v", tr)
	}
}

func params() sipmsg.Params {
	return sipmsg.Params{LocalIP: "127.0.0.1", LocalPort: 1234, Domain: "x", Version: "t"}
}
