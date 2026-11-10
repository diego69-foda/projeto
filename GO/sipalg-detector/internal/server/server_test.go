package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"net"
	"strings"
	"testing"
	"time"

	"sipalg-detector/internal/sipmsg"
)

var (
	params = sipmsg.Params{LocalIP: "192.168.1.10", LocalPort: 54321, Domain: "sip.example.com", Version: "test"}
	src    = &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}
	now    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

func TestRespondEchoesExactBytes(t *testing.T) {
	h := NewHandler(Config{})
	raw := params.BuildRegister().Bytes()
	out := h.Respond(raw, src, 5060, now)
	if out == nil {
		t.Fatal("sem resposta")
	}
	resp, err := sipmsg.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := sipmsg.Parse(raw)
	if !resp.IsResponse() || resp.StartLine != "SIP/2.0 200 OK" {
		t.Errorf("start-line = %q", resp.StartLine)
	}
	dec, err := base64.StdEncoding.DecodeString(resp.Get("X-Rx-B64"))
	if err != nil || string(dec) != string(raw) {
		t.Errorf("X-Rx-B64 não reproduz o datagrama (err=%v)", err)
	}
	if resp.Get("X-Seen-From") != "203.0.113.9:40000" || resp.Get("X-Seen-On") != "5060" {
		t.Errorf("X-Seen-*: %q %q", resp.Get("X-Seen-From"), resp.Get("X-Seen-On"))
	}
	for _, hn := range []string{"Via", "From", "Call-ID", "CSeq"} {
		if resp.Get(hn) != req.Get(hn) {
			t.Errorf("%s não copiado: %q vs %q", hn, resp.Get(hn), req.Get(hn))
		}
	}
	if to := resp.Get("To"); !strings.HasPrefix(to, req.Get("To")+";tag=") {
		t.Errorf("To sem tag: %q", to)
	}
	if resp.Get("Content-Length") != "0" || resp.Get("Contact") != "" {
		t.Error("sem -advertise não deveria haver Contact/corpo")
	}
}

func TestInviteWithAdvertiseFitsInOnePacket(t *testing.T) {
	h := NewHandler(Config{Advertise: "198.51.100.7"})
	out := h.Respond(params.BuildInvite().Bytes(), src, 5060, now)
	resp, err := sipmsg.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	sdp, ok := sipmsg.ParseSDP(resp.Body)
	if !ok || sdp.ConnAddr != "198.51.100.7" || sdp.MediaPort != 5062 {
		t.Errorf("SDP = %+v ok=%v", sdp, ok)
	}
	if !strings.Contains(resp.Get("Contact"), "198.51.100.7:5060") || resp.Get("Content-Type") != "application/sdp" {
		t.Errorf("Contact/Content-Type: %q %q", resp.Get("Contact"), resp.Get("Content-Type"))
	}
	if len(out) > 1400 {
		t.Errorf("resposta com %d bytes: risco de fragmentação (MTU 1500)", len(out))
	}
}

func TestRespondIgnores(t *testing.T) {
	h := NewHandler(Config{})
	valid := params.BuildRegister()
	mk := func(edit func(m *sipmsg.Message)) []byte {
		m, _ := sipmsg.Parse(valid.Bytes())
		edit(m)
		return m.Bytes()
	}
	cases := map[string][]byte{
		"lixo":           []byte("hello"),
		"vazio":          nil,
		"binário":        {0, 1, 2, 0xff},
		"grande demais":  append(valid.Bytes(), make([]byte, MaxDatagram)...),
		"é uma resposta": []byte("SIP/2.0 200 OK\r\nVia: x\r\nCall-ID: 1\r\nUser-Agent: " + sipmsg.UserAgentPrefix + "1\r\n\r\n"),
		"UA estranho":    mk(func(m *sipmsg.Message) { setUA(m, "curl/8") }),
		"sem UA":         mk(func(m *sipmsg.Message) { setUA(m, "") }),
		"sem Via":        mk(func(m *sipmsg.Message) { m.Headers = filter(m.Headers, "via") }),
		"sem Call-ID":    mk(func(m *sipmsg.Message) { m.Headers = filter(m.Headers, "call-id") }),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if out := h.Respond(raw, src, 5060, now); out != nil {
				t.Errorf("deveria ignorar, respondeu %d bytes", len(out))
			}
		})
	}
}

func setUA(m *sipmsg.Message, ua string) {
	m.Headers = filter(m.Headers, "user-agent")
	if ua != "" {
		m.Add("User-Agent", ua)
	}
}

func filter(hs []sipmsg.Header, canon string) []sipmsg.Header {
	var out []sipmsg.Header
	for _, h := range hs {
		if sipmsg.Canon(h.Name) != canon {
			out = append(out, h)
		}
	}
	return out
}

func TestRateLimit(t *testing.T) {
	h := NewHandler(Config{Rate: 1, Burst: 3})
	raw := params.BuildRegister().Bytes()
	for i := range 3 {
		if h.Respond(raw, src, 5060, now) == nil {
			t.Fatalf("pacote %d deveria passar", i)
		}
	}
	if h.Respond(raw, src, 5060, now) != nil {
		t.Error("4º pacote na mesma rajada deveria ser descartado")
	}
	other := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 1}
	if h.Respond(raw, other, 5060, now) == nil {
		t.Error("outro IP não deveria ser afetado")
	}
	if h.Respond(raw, src, 5060, now.Add(2*time.Second)) == nil {
		t.Error("após recarregar tokens deveria passar")
	}
}

func TestRateLimitSweepsIdleEntries(t *testing.T) {
	h := NewHandler(Config{})
	for i := range 100 {
		h.allow(net.IPv4(10, 0, 0, byte(i)).String(), now)
	}
	h.allow("outro", now.Add(5*time.Minute))
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.buckets) != 1 {
		t.Errorf("buckets = %d, esperava 1 após a limpeza", len(h.buckets))
	}
}

func TestRateLimitGlobal(t *testing.T) {
	h := NewHandler(Config{GlobalRate: 1, GlobalBurst: 3})
	src1 := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}
	src2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 1}
	src3 := &net.UDPAddr{IP: net.IPv4(172, 16, 0, 1), Port: 5000}
	raw := params.BuildRegister().Bytes()
	// Deve permitir 3 pacotes no total, independentemente do IP
	for i := range 3 {
		if h.Respond(raw, src1, 5060, now) == nil {
			t.Fatalf("pacote %d global deveria passar", i)
		}
	}
	// 4º pacote deveria ser rejeitado pelo limite global (mesmo que seja IP diferente)
	if h.Respond(raw, src2, 5060, now) != nil {
		t.Error("4º pacote global deveria ser descartado (limite estourado)")
	}
	if h.Respond(raw, src3, 5060, now) != nil {
		t.Error("5º pacote global deveria ser descartado (limite estourado)")
	}
	// Após aguardar, tokens devem ser recarregados
	if h.Respond(raw, src1, 5060, now.Add(2*time.Second)) == nil {
		t.Error("após recarregar tokens globais deveria passar")
	}
}

// ---------------------------------------------------------------- TCP

func startTCPServer(t *testing.T, h *Handler) *net.TCPAddr {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ServeTCP(ctx, ln, h); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return ln.Addr().(*net.TCPAddr)
}

func TestServeTCPAnswersOverSameConnection(t *testing.T) {
	h := NewHandler(Config{})
	addr := startTCPServer(t, h)
	conn, err := net.DialTCP("tcp4", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)

	// Duas mensagens na MESMA conexão: confirma que a conexão é persistente,
	// não "uma troca e fecha".
	for _, raw := range [][]byte{params.BuildRegister().Bytes(), params.BuildInvite().Bytes()} {
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write(raw); err != nil {
			t.Fatal(err)
		}
		out, err := sipmsg.ReadStreamMessage(r, 65535)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := sipmsg.Parse(out)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.IsResponse() || resp.StartLine != "SIP/2.0 200 OK" {
			t.Errorf("start-line = %q", resp.StartLine)
		}
		dec, err := base64.StdEncoding.DecodeString(resp.Get("X-Rx-B64"))
		if err != nil || string(dec) != string(raw) {
			t.Errorf("X-Rx-B64 não reproduz o que foi escrito (err=%v)", err)
		}
		if !strings.HasPrefix(resp.Get("X-Seen-From"), "127.0.0.1:") {
			t.Errorf("X-Seen-From = %q", resp.Get("X-Seen-From"))
		}
	}
}

func TestServeTCPClosesOnMalformedStream(t *testing.T) {
	h := NewHandler(Config{})
	addr := startTCPServer(t, h)
	conn, err := net.DialTCP("tcp4", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Nunca manda o fim dos cabeçalhos: o servidor tem que desistir da
	// conexão (timeout/EOF), não travar o accept loop nem vazar goroutine.
	conn.Write([]byte("REGISTER sip:a SIP/2.0\r\nVia: x\r\n"))
	conn.CloseWrite()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	if n, err := conn.Read(buf); err == nil && n > 0 {
		t.Errorf("não esperava resposta a stream malformado, recebeu %q", buf[:n])
	}
}
