package sipmsg

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"testing"
)

var testParams = Params{LocalIP: "192.168.1.10", LocalPort: 54321, Domain: "sip.example.com", Version: "test"}

func TestBuildParseRoundTrip(t *testing.T) {
	for name, m := range map[string]*Message{
		"REGISTER": testParams.BuildRegister(),
		"INVITE":   testParams.BuildInvite(),
	} {
		t.Run(name, func(t *testing.T) {
			raw := m.Bytes()
			got, err := Parse(raw)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if string(got.Bytes()) != string(raw) {
				t.Errorf("round trip diferente:\n%q\n%q", got.Bytes(), raw)
			}
			if got.Method() != name {
				t.Errorf("Method = %q, quer %q", got.Method(), name)
			}
			if cl := got.Get("Content-Length"); cl != strconv.Itoa(len(got.Body)) {
				t.Errorf("Content-Length = %s, corpo tem %d", cl, len(got.Body))
			}
			if via := got.Get("Via"); !strings.Contains(via, "192.168.1.10:54321;branch=z9hG4bK") || !strings.HasSuffix(via, ";rport") {
				t.Errorf("Via inesperado: %s", via)
			}
			if !strings.HasPrefix(got.Get("user-agent"), UserAgentPrefix) {
				t.Errorf("User-Agent inesperado: %s", got.Get("user-agent"))
			}
			if got.CallID() == "" {
				t.Error("sem Call-ID")
			}
		})
	}
}

func TestCallIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		id := testParams.BuildRegister().CallID()
		if seen[id] {
			t.Fatalf("Call-ID repetido: %s", id)
		}
		seen[id] = true
	}
}

func TestInviteSDP(t *testing.T) {
	m := testParams.BuildInvite()
	sdp, ok := ParseSDP(m.Body)
	if !ok {
		t.Fatal("SDP não reconhecido")
	}
	if sdp.ConnAddr != "192.168.1.10" || sdp.OriginAddr != "192.168.1.10" || sdp.MediaPort != 54323 {
		t.Errorf("SDP = %+v", sdp)
	}
	if m.Get("content-type") != "application/sdp" {
		t.Errorf("Content-Type = %q", m.Get("content-type"))
	}
}

func TestRTPPortStaysValid(t *testing.T) {
	if p := (Params{LocalPort: 65535}).RTPPort(); p < 1 || p > 65535 {
		t.Errorf("RTPPort = %d", p)
	}
}

func TestCompactHeadersAndFolding(t *testing.T) {
	raw := "OPTIONS sip:a@b SIP/2.0\r\nv: SIP/2.0/UDP 1.2.3.4:5060\r\ni: abc\r\nSubject: linha1\r\n  linha2\r\n\r\n"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.Get("Via") != "SIP/2.0/UDP 1.2.3.4:5060" || m.CallID() != "abc" {
		t.Errorf("forma compacta não resolvida: %+v", m.Headers)
	}
	if m.Get("subject") != "linha1 linha2" {
		t.Errorf("folding = %q", m.Get("subject"))
	}
}

func TestURIHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"<sip:algtest@192.168.1.10:54321>;expires=300":       "192.168.1.10:54321",
		"<sip:192.168.1.10>":                                 "192.168.1.10",
		`"Fulano" <sips:fulano@host.com:5061;transport=tls>`: "host.com:5061",
		"sem uri": "",
	} {
		if got := URIHostPort(in); got != want {
			t.Errorf("URIHostPort(%q) = %q, quer %q", in, got, want)
		}
	}
}

func TestParseMalformed(t *testing.T) {
	for name, in := range map[string]string{
		"vazio":                  "",
		"sem CRLF CRLF":          "REGISTER sip:a SIP/2.0\r\nVia: x\r\n",
		"linha inicial lixo":     "lixo\r\n\r\n",
		"status curto":           "SIP/2.0 \r\n\r\n",
		"header sem dois-pontos": "REGISTER sip:a SIP/2.0\r\nsemdoispontos\r\n\r\n",
		"binário":                "\x00\xff\xfe\r\n\r\n\x00",
		"só CRLF":                "\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(in)); err == nil {
				t.Error("esperava erro")
			}
		})
	}
	// SDP malformado não deve entrar em pânico.
	for _, s := range []string{"", "v=", "v=0\r\no=\r\nc=\r\nm=", "v=0\r\nm=audio abc", "x"} {
		ParseSDP(s)
	}
}

func TestParamsTransportTCP(t *testing.T) {
	p := testParams
	p.Transport = "tcp"
	via := p.BuildRegister().Get("Via")
	if !strings.HasPrefix(via, "SIP/2.0/TCP ") {
		t.Errorf("Via = %q, queria transporte TCP", via)
	}
	if strings.Contains(via, "rport") {
		t.Errorf("Via = %q, rport não faz sentido em TCP", via)
	}
}

func TestReadStreamMessage(t *testing.T) {
	reg := testParams.BuildRegister()
	inv := testParams.BuildInvite() // tem corpo (SDP), exercita Content-Length > 0

	t.Run("uma mensagem sem corpo", func(t *testing.T) {
		r := bufio.NewReader(bytes.NewReader(reg.Bytes()))
		got, err := ReadStreamMessage(r, 65535)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(reg.Bytes()) {
			t.Errorf("got %q, quer %q", got, reg.Bytes())
		}
	})

	t.Run("uma mensagem com corpo", func(t *testing.T) {
		r := bufio.NewReader(bytes.NewReader(inv.Bytes()))
		got, err := ReadStreamMessage(r, 65535)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(inv.Bytes()) {
			t.Errorf("got %q, quer %q", got, inv.Bytes())
		}
	})

	t.Run("duas mensagens seguidas no mesmo stream", func(t *testing.T) {
		stream := append(append([]byte{}, reg.Bytes()...), inv.Bytes()...)
		r := bufio.NewReader(bytes.NewReader(stream))
		first, err := ReadStreamMessage(r, 65535)
		if err != nil {
			t.Fatal(err)
		}
		if string(first) != string(reg.Bytes()) {
			t.Errorf("primeira = %q, quer REGISTER", first)
		}
		second, err := ReadStreamMessage(r, 65535)
		if err != nil {
			t.Fatal(err)
		}
		if string(second) != string(inv.Bytes()) {
			t.Errorf("segunda = %q, quer INVITE", second)
		}
	})

	t.Run("stream cortado no meio do corpo", func(t *testing.T) {
		full := inv.Bytes()
		truncated := full[:len(full)-5] // corta antes do fim do corpo declarado no Content-Length
		r := bufio.NewReader(bytes.NewReader(truncated))
		if _, err := ReadStreamMessage(r, 65535); err == nil {
			t.Error("esperava erro (stream fechou antes do corpo completo)")
		}
	})

	t.Run("cabeçalho nunca termina", func(t *testing.T) {
		r := bufio.NewReader(bytes.NewReader([]byte("REGISTER sip:a SIP/2.0\r\nVia: x\r\n")))
		if _, err := ReadStreamMessage(r, 65535); err == nil {
			t.Error("esperava erro (sem CRLFCRLF)")
		}
	})

	t.Run("maxLen respeitado", func(t *testing.T) {
		r := bufio.NewReader(bytes.NewReader(inv.Bytes()))
		if _, err := ReadStreamMessage(r, 10); err == nil {
			t.Error("esperava erro (mensagem maior que maxLen)")
		}
	})
}
