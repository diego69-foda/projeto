package analyze

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"sipalg-detector/internal/server"
	"sipalg-detector/internal/sipmsg"
)

var params = sipmsg.Params{LocalIP: "192.168.1.10", LocalPort: 54321, Domain: "sip.example.com", Version: "test"}

// mutate parseia raw, aplica fn e reserializa recalculando o Content-Length (como um ALG faria).
func mutate(t *testing.T, raw []byte, fn func(m *sipmsg.Message)) []byte {
	t.Helper()
	m, err := sipmsg.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	fn(m)
	for i := range m.Headers {
		if sipmsg.Canon(m.Headers[i].Name) == "content-length" {
			m.Headers[i].Value = strconv.Itoa(len(m.Body))
		}
	}
	return m.Bytes()
}

func setHeader(m *sipmsg.Message, name string, fn func(string) string) {
	for i := range m.Headers {
		if sipmsg.Canon(m.Headers[i].Name) == sipmsg.Canon(name) {
			m.Headers[i].Value = fn(m.Headers[i].Value)
		}
	}
}

func replace(old, new string) func(string) string {
	return func(s string) string { return strings.Replace(s, old, new, 1) }
}

func kinds(fs []Finding) map[Kind]int {
	m := map[Kind]int{}
	for _, f := range fs {
		m[f.Kind]++
	}
	return m
}

func TestDiffOutbound(t *testing.T) {
	reg := params.BuildRegister().Bytes()
	inv := params.BuildInvite().Bytes()

	tests := []struct {
		name string
		raw  []byte
		fn   func(m *sipmsg.Message)
		want map[Kind]int // vazio = nenhum finding
	}{
		{"idêntico", reg, func(*sipmsg.Message) {}, nil},
		{"Via reescrito", reg, func(m *sipmsg.Message) {
			setHeader(m, "Via", replace("192.168.1.10", "203.0.113.9"))
		}, map[Kind]int{ViaSentByChanged: 1}},
		{"Via reescrito com IP mais longo (sem inflar)", inv, func(m *sipmsg.Message) {
			setHeader(m, "Via", replace("192.168.1.10", "203.0.113.199"))
		}, map[Kind]int{ViaSentByChanged: 1}},
		{"Via ganha received e rport", reg, func(m *sipmsg.Message) {
			setHeader(m, "Via", func(v string) string { return strings.Replace(v, ";rport", ";rport=54321;received=203.0.113.9", 1) })
		}, map[Kind]int{ViaParamAdded: 2}},
		{"Contact reescrito", reg, func(m *sipmsg.Message) {
			setHeader(m, "Contact", replace("192.168.1.10:54321", "203.0.113.9:40000"))
		}, map[Kind]int{ContactChanged: 1}},
		{"SDP c= e o= reescritos", inv, func(m *sipmsg.Message) {
			m.Body = strings.ReplaceAll(m.Body, "192.168.1.10", "203.0.113.9")
		}, map[Kind]int{SDPConnAddrChanged: 1, SDPOriginAddrChanged: 1}},
		{"porta RTP alterada", inv, func(m *sipmsg.Message) {
			m.Body = strings.Replace(m.Body, "m=audio 54323", "m=audio 61000", 1)
		}, map[Kind]int{SDPMediaPortChanged: 1}},
		{"tudo de uma vez (INVITE)", inv, func(m *sipmsg.Message) {
			setHeader(m, "Via", replace("192.168.1.10", "203.0.113.9"))
			setHeader(m, "Contact", replace("192.168.1.10", "203.0.113.9"))
			m.Body = strings.ReplaceAll(m.Body, "192.168.1.10", "203.0.113.9")
		}, map[Kind]int{ViaSentByChanged: 1, ContactChanged: 1, SDPConnAddrChanged: 1, SDPOriginAddrChanged: 1}},
		{"header removido", reg, func(m *sipmsg.Message) {
			for i, h := range m.Headers {
				if h.Name == "User-Agent" {
					m.Headers = append(m.Headers[:i], m.Headers[i+1:]...)
					return
				}
			}
		}, map[Kind]int{HeaderRemoved: 1}},
		{"header adicionado", reg, func(m *sipmsg.Message) { m.Add("X-Intruso", "1") }, map[Kind]int{HeaderAdded: 1}},
		{"valor alterado (To)", reg, func(m *sipmsg.Message) {
			setHeader(m, "To", replace("sip.example.com", "outro.com"))
		}, map[Kind]int{HeaderValueChanged: 1}},
		{"reordenado", reg, func(m *sipmsg.Message) { m.Headers[1], m.Headers[2] = m.Headers[2], m.Headers[1] }, map[Kind]int{HeaderReordered: 1}},
		{"outras linhas do SDP", inv, func(m *sipmsg.Message) {
			m.Body = strings.Replace(m.Body, "a=rtpmap:8 PCMA/8000\r\n", "", 1)
		}, map[Kind]int{BodyChanged: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rx := mutate(t, tc.raw, tc.fn)
			got, err := DiffOutbound(tc.raw, rx)
			if err != nil {
				t.Fatal(err)
			}
			gk := kinds(got)
			if len(gk) != len(tc.want) {
				t.Fatalf("kinds = %v, quer %v\n%v", gk, tc.want, got)
			}
			for k, n := range tc.want {
				if gk[k] != n {
					t.Errorf("kinds[%s] = %d, quer %d (%v)", k, gk[k], n, got)
				}
			}
			for _, f := range got {
				if f.Direction != Outbound || f.Strong != f.Kind.Strong() {
					t.Errorf("finding inconsistente: %+v", f)
				}
			}
		})
	}
}

func TestDiffOutboundContentLengthAlone(t *testing.T) {
	reg := params.BuildRegister().Bytes()
	rx := []byte(strings.Replace(string(reg), "Content-Length: 0", "Content-Length: 5", 1))
	got, _ := DiffOutbound(reg, rx)
	if k := kinds(got); k[BodyLengthChanged] != 1 || len(k) != 1 {
		t.Errorf("got %v", got)
	}
}

func TestDiffOutboundInvalidRx(t *testing.T) {
	got, err := DiffOutbound(params.BuildRegister().Bytes(), []byte("lixo"))
	if err != nil || len(got) != 1 || got[0].Kind != BodyChanged {
		t.Errorf("got %v, %v", got, err)
	}
}

// respond usa o servidor real para gerar a resposta de um request.
func respond(t *testing.T, raw []byte, advertise string) (*sipmsg.Message, *sipmsg.Message) {
	t.Helper()
	h := server.NewHandler(server.Config{Advertise: advertise})
	out := h.Respond(raw, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}, 5060, time.Now())
	if out == nil {
		t.Fatal("servidor ignorou o request")
	}
	resp, err := sipmsg.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	rx, _ := sipmsg.Parse(raw)
	return resp, rx
}

func TestCheckInbound(t *testing.T) {
	inv := params.BuildInvite().Bytes()

	t.Run("resposta íntegra", func(t *testing.T) {
		for _, adv := range []string{"", "198.51.100.7"} {
			resp, rx := respond(t, inv, adv)
			if got := CheckInbound(resp, rx, adv); len(got) != 0 {
				t.Errorf("adv=%q: findings inesperados: %v", adv, got)
			}
		}
	})
	t.Run("Via reescrito na volta", func(t *testing.T) {
		resp, rx := respond(t, inv, "")
		setHeader(resp, "Via", replace("192.168.1.10", "10.9.9.9"))
		got := CheckInbound(resp, rx, "")
		if k := kinds(got); k[ViaSentByChanged] != 1 || len(k) != 1 || got[0].Direction != Inbound {
			t.Errorf("got %v", got)
		}
	})
	t.Run("SDP da resposta incoerente com o Contact", func(t *testing.T) {
		resp, rx := respond(t, inv, "198.51.100.7")
		resp.Body = strings.ReplaceAll(resp.Body, "198.51.100.7", "10.0.0.1")
		setHeader(resp, "Content-Length", func(string) string { return strconv.Itoa(len(resp.Body)) })
		k := kinds(CheckInbound(resp, rx, "198.51.100.7"))
		if k[SDPConnAddrChanged] != 1 || k[SDPOriginAddrChanged] != 0 {
			t.Errorf("kinds = %v", k)
		}
	})
	t.Run("Contact e SDP reescritos juntos para o mesmo endereço errado", func(t *testing.T) {
		// Coerentes entre si (Contact == SDP c=), mas nenhum dos dois é o
		// servidor real: a checagem de coerência interna, sozinha, não pega isso.
		resp, rx := respond(t, inv, "198.51.100.7")
		setHeader(resp, "Contact", replace("198.51.100.7", "10.0.0.1"))
		resp.Body = strings.ReplaceAll(resp.Body, "198.51.100.7", "10.0.0.1")
		setHeader(resp, "Content-Length", func(string) string { return strconv.Itoa(len(resp.Body)) })
		k := kinds(CheckInbound(resp, rx, "198.51.100.7"))
		if k[ContactChanged] != 1 || k[SDPConnAddrChanged] != 1 {
			t.Errorf("kinds = %v, esperava ContactChanged e SDPConnAddrChanged (reescrita consistente não deveria passar batido)", k)
		}
	})
	t.Run("Content-Length incoerente", func(t *testing.T) {
		resp, rx := respond(t, inv, "198.51.100.7")
		setHeader(resp, "Content-Length", func(string) string { return "3" })
		if k := kinds(CheckInbound(resp, rx, "198.51.100.7")); k[BodyLengthChanged] != 1 {
			t.Errorf("kinds = %v", k)
		}
	})
}

func TestDetectNAT(t *testing.T) {
	local := &net.UDPAddr{IP: net.IPv4(192, 168, 1, 10), Port: 54321}
	cases := []struct {
		seen             string
		translated, keep bool
	}{
		{"192.168.1.10:54321", false, true},
		{"203.0.113.9:54321", true, true},
		{"203.0.113.9:61000", true, false},
	}
	for _, c := range cases {
		n := DetectNAT(local, c.seen)
		if n.Translated != c.translated || n.PortPreserved != c.keep {
			t.Errorf("%s: %+v", c.seen, n)
		}
	}
	if DetectNAT(local, "lixo") != nil {
		t.Error("esperava nil")
	}
}

// ---------------------------------------------------------------- veredito

func okT() TestResult   { return TestResult{Responded: true, Identical: true} }
func lostT() TestResult { return TestResult{} }
func strongT() TestResult {
	return TestResult{Responded: true, Findings: []Finding{newFinding(Outbound, ViaSentByChanged, "Via", "x", "a", "b")}}
}
func weakT() TestResult {
	return TestResult{Responded: true, Findings: []Finding{newFinding(Outbound, HeaderRemoved, "User-Agent", "x", "a", "")}}
}
func port(p int, ts ...TestResult) PortResult { return PortResult{Name: "x", Port: p, Tests: ts} }

func TestVerdictMatrix(t *testing.T) {
	cases := []struct {
		name     string
		sip, ctl PortResult
		want     Verdict
		exit     int
	}{
		{"tudo limpo", port(5060, okT(), okT(), okT()), port(15060, okT(), okT(), okT()), Clean, 0},
		{"só SIP forte", port(5060, strongT(), strongT(), okT()), port(15060, okT(), okT(), okT()), ALGDetected, 1},
		{"SIP forte, controle só fraco", port(5060, strongT()), port(15060, weakT()), ALGDetected, 1},
		{"ambas fortes", port(5060, strongT()), port(15060, strongT()), ALGDetectedAllPorts, 1},
		{"SIP forte, controle sem resposta", port(5060, strongT()), port(15060, lostT(), lostT()), ALGDetected, 1},
		{"SIP só fraco", port(5060, weakT(), okT()), port(15060, okT(), okT()), Suspect, 2},
		{"SIP limpo, controle forte", port(5060, okT()), port(15060, strongT()), Inconclusive, 2},
		{"SIP sem resposta, controle ok", port(5060, lostT(), lostT()), port(15060, okT(), okT()), Suspect, 2},
		{"ambos sem resposta", port(5060, lostT(), lostT()), port(15060, lostT(), lostT()), Inconclusive, 2},
		{"perda só na SIP", port(5060, okT(), lostT()), port(15060, okT(), okT()), Suspect, 2},
		{"perda nas duas", port(5060, okT(), lostT()), port(15060, okT(), lostT()), Suspect, 2},
		{"controle sem resposta, SIP limpa", port(5060, okT(), okT()), port(15060, lostT(), lostT()), Clean, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := BuildReport("h", c.sip, c.ctl)
			if r.Verdict != c.want || r.ExitCode != c.exit || r.Reason == "" {
				t.Errorf("veredito = %s (exit %d, %q), quer %s (exit %d)", r.Verdict, r.ExitCode, r.Reason, c.want, c.exit)
			}
		})
	}
}

func TestInconsistent(t *testing.T) {
	if !BuildReport("h", port(5060, strongT(), okT()), port(15060, okT())).Inconsistent {
		t.Error("esperava inconsistente")
	}
	if BuildReport("h", port(5060, strongT(), strongT()), port(15060, okT())).Inconsistent {
		t.Error("não deveria ser inconsistente")
	}
}

func TestWriteHuman(t *testing.T) {
	r := BuildReport("1.2.3.4", port(5060, strongT(), lostT()), port(15060, okT()))
	var sb strings.Builder
	r.WriteHuman(&sb, true)
	out := sb.String()
	for _, want := range []string{"VEREDITO", "ViaSentByChanged", "sem resposta", "Recomendações"} {
		if !strings.Contains(out, want) {
			t.Errorf("saída sem %q", want)
		}
	}
	if !utf8.ValidString(out) {
		t.Error("saída não é UTF-8 válido")
	}
}
