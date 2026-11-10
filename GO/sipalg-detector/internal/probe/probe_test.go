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
	outbound bool         // reescreve cliente -> servidor (todas as trocas)
	inbound  bool         // reescreve servidor -> cliente (todas as trocas)
	drop     bool         // descarta tudo (todas as trocas)

	// Thresholds para simular comportamento intermitente/parcial (pinhole
	// expirando, ALG que só age de vez em quando). 0 = desabilitado, usa só
	// as flags booleanas acima; N>0 = a partir da N-ésima troca (1-indexed).
	outboundFrom, inboundFrom, dropFrom int

	// Hooks para reescrita customizada (ex.: só um campo), no lugar do
	// rewrite() padrão. Se definidos, têm prioridade sobre outbound/inbound.
	mutateOut, mutateIn func([]byte) []byte

	mu     sync.Mutex
	client *net.UDPAddr
	seq    int // número da troca atual (incrementa a cada pacote cliente->servidor)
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
			a.seq++
			seq := a.seq
			a.mu.Unlock()
			if a.drop || (a.dropFrom > 0 && seq >= a.dropFrom) {
				continue
			}
			data := append([]byte(nil), buf[:n]...)
			switch {
			case a.mutateOut != nil:
				data = a.mutateOut(data)
			case a.outbound || (a.outboundFrom > 0 && seq >= a.outboundFrom):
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
			seq := a.seq
			a.mu.Unlock()
			data := append([]byte(nil), buf[:n]...)
			switch {
			case a.mutateIn != nil:
				data = a.mutateIn(data)
			case a.inbound || (a.inboundFrom > 0 && seq >= a.inboundFrom):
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

// ---------------------------------------------------------------- matriz de cenários (ida/volta/bidirecional/NAT/perda/parcial)

func TestALGBidirectionalOnSIPPort(t *testing.T) {
	// outbound usa o rewrite padrão (127.0.0.1 -> fakePublicIP); a volta tem
	// que usar um alvo diferente, senão a segunda reescrita é um no-op em
	// cima da primeira (o Via já não tem mais "127.0.0.1" pra substituir).
	const backLeg = "198.51.100.50"
	sip, ctl := setup(t, "", true, false, false, false, false, false)
	sip.mutateIn = func(data []byte) []byte {
		m, err := sipmsg.Parse(data)
		if err != nil {
			return data
		}
		for i, h := range m.Headers {
			switch sipmsg.Canon(h.Name) {
			case "via", "contact":
				m.Headers[i].Value = strings.ReplaceAll(h.Value, fakePublicIP, backLeg)
			}
		}
		return m.Bytes()
	}
	r := run(t, sip, ctl)
	if r.Verdict != analyze.ALGDetected || r.ExitCode != 1 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	out, in := kinds(r.SIP, analyze.Outbound), kinds(r.SIP, analyze.Inbound)
	if !out[analyze.ViaSentByChanged] {
		t.Errorf("esperava reescrita na ida: %v", out)
	}
	if !in[analyze.ViaSentByChanged] {
		t.Errorf("esperava reescrita na volta: %v", in)
	}
	for _, tr := range r.Control.Tests {
		if len(tr.Findings) != 0 {
			t.Errorf("controle deveria estar limpo: %v", tr.Findings)
		}
	}
}

func TestNATWithoutALGIsNotFlaggedAsALG(t *testing.T) {
	// Regressão do bug original: todo teste aqui passa por um proxy loopback
	// que remapeia a porta de origem (NAT real), sem nenhuma reescrita de
	// SIP. NAT sozinho nunca pode virar veredito de ALG.
	r := scenario(t, "", false, false, false, false, false, false)
	if r.Verdict != analyze.Clean || r.ExitCode != 0 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	for _, p := range []analyze.PortResult{r.SIP, r.Control} {
		if p.NAT == nil || !p.NAT.Translated {
			t.Errorf("%s: esperava NAT detectado (porta remapeada pelo proxy)", p.Name)
		}
		for _, tr := range p.Tests {
			if len(tr.Findings) != 0 {
				t.Errorf("%s/%s: NAT não deveria gerar findings: %v", p.Name, tr.Name, tr.Findings)
			}
		}
	}
}

func TestPartialLossOnSIPPortOnly(t *testing.T) {
	sip, ctl := setup(t, "", false, false, false, false, false, false)
	sip.dropFrom = 2 // primeira troca passa, as seguintes caem
	r := run(t, sip, ctl)
	if r.Verdict != analyze.Suspect || r.ExitCode != 2 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
}

func TestPartialLossOnBothPorts(t *testing.T) {
	sip, ctl := setup(t, "", false, false, false, false, false, false)
	sip.dropFrom = 2
	ctl.dropFrom = 2
	r := run(t, sip, ctl)
	if r.Verdict != analyze.Suspect || r.ExitCode != 2 {
		t.Fatalf("veredito = %s (%s), queria SUSPECT (perda parcial nos dois lados não é CLEAN)", r.Verdict, r.Reason)
	}
}

func TestIntermittentRewriteIsInconsistent(t *testing.T) {
	// Simula pinhole/ALG que só passa a agir a partir de certo ponto: parte
	// dos testes vem limpa, parte alterada.
	sip, ctl := setup(t, "", false, false, false, false, false, false)
	sip.outboundFrom = 2
	r := run(t, sip, ctl)
	if !r.Inconsistent {
		t.Fatalf("esperava Inconsistent=true (%s)", r.Reason)
	}
	if r.Verdict != analyze.ALGDetected {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
}

func TestPartialFieldRewriteStillDetected(t *testing.T) {
	// ALG "capenga": só reescreve o Via, nunca toca Contact/SDP. Reescrita
	// parcial de campos ainda tem que ser detectada.
	sip, ctl := setup(t, "", false, false, false, false, false, false)
	sip.mutateOut = func(data []byte) []byte {
		m, err := sipmsg.Parse(data)
		if err != nil {
			return data
		}
		for i, h := range m.Headers {
			if sipmsg.Canon(h.Name) == "via" {
				m.Headers[i].Value = strings.ReplaceAll(h.Value, "127.0.0.1", fakePublicIP)
			}
		}
		return m.Bytes()
	}
	r := run(t, sip, ctl)
	if r.Verdict != analyze.ALGDetected || r.ExitCode != 1 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	got := kinds(r.SIP, analyze.Outbound)
	if !got[analyze.ViaSentByChanged] {
		t.Errorf("esperava ViaSentByChanged: %v", got)
	}
	if got[analyze.ContactChanged] || got[analyze.SDPConnAddrChanged] || got[analyze.SDPOriginAddrChanged] {
		t.Errorf("Contact/SDP não foram tocados, não deveriam aparecer: %v", got)
	}
}

// ---------------------------------------------------------------- TCP (sinal cruzado)

func TestTCPNotListeningDegradesGracefully(t *testing.T) {
	// A porta SIP (UDP, via fakeALG) não tem NADA escutando em TCP no mesmo
	// número. Run() não pode falhar por isso, só marcar TCP como não testado.
	sip, ctl := setup(t, "", false, false, false, false, false, false)
	r, err := Run(Config{
		Host: "127.0.0.1", Port: sip.port(), ControlPort: ctl.port(),
		Timeout: 300 * time.Millisecond, Retries: 0, Repeat: 1, Version: "test", TCP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != analyze.Clean || r.ExitCode != 0 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	if r.TCP.Tested {
		t.Error("TCP.Tested deveria ser false (nada escutando)")
	}
	if r.TCP.Error == "" {
		t.Error("TCP.Error deveria explicar por que não testou")
	}
}

func TestTCPCleanCorroboratesUDPALG(t *testing.T) {
	// UDP na porta SIP passa por um fakeALG que reescreve a ida (ALGDetected).
	// TCP, no MESMO número de porta, vai direto pro daemon real (sem ALG no
	// meio) — simula um roteador que só mexe em UDP. O resultado tem que
	// corroborar, sem mudar o veredito que já estava certo.
	h := server.NewHandler(server.Config{})
	sipSrv := startServer(t, h)
	sip := newFakeALG(t, sipSrv, true, false, false) // reescreve a ida em UDP
	ctl := newFakeALG(t, sipSrv, false, false, false)

	port := sip.port()
	tcpLn, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { server.ServeTCP(ctx, tcpLn, h); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	r, err := Run(Config{
		Host: "127.0.0.1", Port: port, ControlPort: ctl.port(),
		Timeout: 300 * time.Millisecond, Retries: 0, Repeat: 1, Version: "test", TCP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != analyze.ALGDetected || r.ExitCode != 1 {
		t.Fatalf("veredito = %s (%s)", r.Verdict, r.Reason)
	}
	if !r.TCP.Tested {
		t.Fatalf("TCP deveria ter sido testado (erro: %s)", r.TCP.Error)
	}
	for _, tr := range r.TCP.Port.Tests {
		if len(tr.Findings) != 0 {
			t.Errorf("TCP deveria estar limpo: %v", tr.Findings)
		}
	}
	if !strings.Contains(r.Reason, "TCP") {
		t.Errorf("Reason deveria mencionar o reforço do TCP: %q", r.Reason)
	}
}
