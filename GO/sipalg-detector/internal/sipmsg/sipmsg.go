// Package sipmsg constrói e interpreta as mensagens SIP/SDP usadas no teste.
package sipmsg

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	SIPVersion      = "SIP/2.0"
	UserAgentPrefix = "SIP-ALG-Detector/"
)

// Header é um cabeçalho preservando nome e ordem originais.
type Header struct {
	Name  string
	Value string
}

// Message é uma requisição ou resposta SIP.
type Message struct {
	StartLine string
	Headers   []Header
	Body      string
}

var compactNames = map[string]string{
	"v": "via", "f": "from", "t": "to", "i": "call-id",
	"m": "contact", "c": "content-type", "l": "content-length",
}

// Canon devolve o nome canônico (minúsculo, forma longa) de um cabeçalho.
func Canon(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if long, ok := compactNames[n]; ok {
		return long
	}
	return n
}

func (m *Message) IsResponse() bool { return strings.HasPrefix(m.StartLine, SIPVersion) }

// Method devolve o método de uma requisição ("" para respostas).
func (m *Message) Method() string {
	if m.IsResponse() {
		return ""
	}
	if f := strings.Fields(m.StartLine); len(f) > 0 {
		return strings.ToUpper(f[0])
	}
	return ""
}

// Get devolve o valor do primeiro cabeçalho com esse nome ("" se ausente).
func (m *Message) Get(name string) string {
	c := Canon(name)
	for _, h := range m.Headers {
		if Canon(h.Name) == c {
			return h.Value
		}
	}
	return ""
}

// GetAll devolve todos os valores com esse nome, em ordem.
func (m *Message) GetAll(name string) []string {
	c := Canon(name)
	var out []string
	for _, h := range m.Headers {
		if Canon(h.Name) == c {
			out = append(out, h.Value)
		}
	}
	return out
}

func (m *Message) CallID() string { return m.Get("call-id") }

func (m *Message) Add(name, value string) {
	m.Headers = append(m.Headers, Header{Name: name, Value: value})
}

// SetBody define o corpo e acrescenta Content-Type (se houver corpo) e Content-Length.
func (m *Message) SetBody(contentType, body string) {
	if body != "" {
		m.Add("Content-Type", contentType)
	}
	m.Add("Content-Length", strconv.Itoa(len(body)))
	m.Body = body
}

// Bytes serializa a mensagem com CRLF.
func (m *Message) Bytes() []byte {
	var b strings.Builder
	b.WriteString(m.StartLine)
	b.WriteString("\r\n")
	for _, h := range m.Headers {
		b.WriteString(h.Name)
		b.WriteString(": ")
		b.WriteString(h.Value)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	b.WriteString(m.Body)
	return []byte(b.String())
}

// Parse interpreta um datagrama SIP. Nunca entra em pânico com entrada malformada.
func Parse(data []byte) (*Message, error) {
	s := string(data)
	idx := strings.Index(s, "\r\n\r\n")
	if idx < 0 {
		return nil, errors.New("fim de cabeçalhos (CRLF CRLF) não encontrado")
	}
	lines := strings.Split(s[:idx], "\r\n")
	start := lines[0]
	f := strings.Fields(start)
	switch {
	case strings.HasPrefix(start, SIPVersion+" "):
		if len(f) < 2 {
			return nil, errors.New("linha de status inválida")
		}
	case len(f) == 3 && f[2] == SIPVersion:
	default:
		return nil, fmt.Errorf("linha inicial inválida: %q", truncate(start, 60))
	}
	m := &Message{StartLine: start, Body: s[idx+4:]}
	for _, ln := range lines[1:] {
		if ln != "" && (ln[0] == ' ' || ln[0] == '\t') && len(m.Headers) > 0 {
			last := &m.Headers[len(m.Headers)-1]
			last.Value += " " + strings.TrimSpace(ln)
			continue
		}
		i := strings.IndexByte(ln, ':')
		if i <= 0 {
			return nil, fmt.Errorf("cabeçalho inválido: %q", truncate(ln, 60))
		}
		m.Headers = append(m.Headers, Header{
			Name:  strings.TrimSpace(ln[:i]),
			Value: strings.TrimSpace(ln[i+1:]),
		})
	}
	return m, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// ReadStreamMessage lê uma mensagem SIP completa de um stream orientado a
// conexão (TCP): cabeçalhos até CRLFCRLF, depois exatamente Content-Length
// bytes de corpo (TCP não tem fronteira de datagrama como UDP, então não dá
// pra só ler "um pacote"). maxLen limita o tamanho total contra peer
// malicioso ou quebrado que nunca manda o fim dos cabeçalhos.
func ReadStreamMessage(r *bufio.Reader, maxLen int) ([]byte, error) {
	var head bytes.Buffer
	for {
		line, err := r.ReadBytes('\n')
		head.Write(line)
		if head.Len() > maxLen {
			return nil, fmt.Errorf("cabeçalhos excedem %d bytes", maxLen)
		}
		if err != nil {
			return nil, err
		}
		if bytes.HasSuffix(head.Bytes(), []byte("\r\n\r\n")) {
			break
		}
	}
	clen := 0
	for _, ln := range strings.Split(head.String(), "\r\n") {
		name, val, ok := strings.Cut(ln, ":")
		if ok && Canon(name) == "content-length" {
			clen, _ = strconv.Atoi(strings.TrimSpace(val))
		}
	}
	if clen < 0 || head.Len()+clen > maxLen {
		return nil, fmt.Errorf("corpo (%d bytes) excede o limite de %d", clen, maxLen)
	}
	out := append([]byte(nil), head.Bytes()...)
	if clen > 0 {
		body := make([]byte, clen)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		out = append(out, body...)
	}
	return out, nil
}

// RandHex devolve n bytes aleatórios (crypto/rand) em hexadecimal.
func RandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand indisponível: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// Params reúne o que é necessário para montar as mensagens de teste.
type Params struct {
	LocalIP   string // IP local real do socket
	LocalPort int    // porta local real do socket
	Domain    string // host do servidor, usado nas URIs
	Version   string // versão do detector (User-Agent)
	Transport string // "UDP" ou "TCP"; vazio = "UDP" (compatibilidade)
}

// transport devolve o transporte em maiúsculas, com "UDP" como padrão.
func (p Params) transport() string {
	if p.Transport == "" {
		return "UDP"
	}
	return strings.ToUpper(p.Transport)
}

// RTPPort é a porta de mídia anunciada no SDP (porta local + 2, sempre válida).
func (p Params) RTPPort() int {
	if p.LocalPort+2 > 65535 {
		return p.LocalPort - 2
	}
	return p.LocalPort + 2
}

func (p Params) common(method, ruri string) *Message {
	m := &Message{StartLine: fmt.Sprintf("%s %s %s", method, ruri, SIPVersion)}
	via := fmt.Sprintf("SIP/2.0/%s %s:%d;branch=z9hG4bK%s", p.transport(), p.LocalIP, p.LocalPort, RandHex(6))
	if p.transport() == "UDP" {
		via += ";rport" // rport (RFC 3581) só faz sentido em UDP
	}
	m.Add("Via", via)
	m.Add("Max-Forwards", "70")
	m.Add("From", fmt.Sprintf("<sip:algtest@%s>;tag=%s", p.Domain, RandHex(4)))
	return m
}

func (p Params) tail(m *Message, cseq string) {
	m.Add("Call-ID", RandHex(10)+"@"+p.LocalIP)
	m.Add("CSeq", cseq)
	m.Add("User-Agent", UserAgentPrefix+p.Version)
}

// BuildRegister monta um REGISTER sem corpo.
func (p Params) BuildRegister() *Message {
	m := p.common("REGISTER", "sip:"+p.Domain)
	m.Add("To", fmt.Sprintf("<sip:algtest@%s>", p.Domain))
	p.tail(m, "1 REGISTER")
	m.Add("Contact", fmt.Sprintf("<sip:algtest@%s:%d>;expires=300", p.LocalIP, p.LocalPort))
	m.SetBody("", "")
	return m
}

// BuildInvite monta um INVITE com SDP (onde o ALG costuma agir).
func (p Params) BuildInvite() *Message {
	m := p.common("INVITE", "sip:echo@"+p.Domain)
	m.Add("To", fmt.Sprintf("<sip:echo@%s>", p.Domain))
	p.tail(m, "1 INVITE")
	m.Add("Contact", fmt.Sprintf("<sip:algtest@%s:%d>", p.LocalIP, p.LocalPort))
	m.SetBody("application/sdp", BuildSDP(p.LocalIP, p.RTPPort()))
	return m
}

// BuildSDP gera uma oferta SDP mínima (áudio PCMU/PCMA).
func BuildSDP(ip string, port int) string {
	id := time.Now().Unix()
	return fmt.Sprintf("v=0\r\no=- %d %d IN IP4 %s\r\ns=SIP ALG Test\r\nc=IN IP4 %s\r\nt=0 0\r\n"+
		"m=audio %d RTP/AVP 0 8\r\na=rtpmap:0 PCMU/8000\r\na=rtpmap:8 PCMA/8000\r\na=sendrecv\r\n",
		id, id, ip, ip, port)
}

// SDP guarda os campos relevantes para detectar reescrita.
type SDP struct {
	OriginAddr string
	ConnAddr   string
	MediaPort  int
	Other      []string // demais linhas (exceto o=, c=, m=)
}

// ParseSDP interpreta um corpo SDP; ok=false se não parecer SDP.
func ParseSDP(body string) (SDP, bool) {
	var s SDP
	if !strings.HasPrefix(body, "v=") {
		return s, false
	}
	seenMedia := false
	for _, ln := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		f := strings.Fields(ln[min(2, len(ln)):])
		switch {
		case strings.HasPrefix(ln, "o="):
			if len(f) >= 6 {
				s.OriginAddr = f[5]
			}
		case strings.HasPrefix(ln, "c="):
			if len(f) >= 3 && s.ConnAddr == "" {
				s.ConnAddr = f[2]
			}
		case strings.HasPrefix(ln, "m="):
			if len(f) >= 2 && !seenMedia {
				seenMedia = true
				p, _, _ := strings.Cut(f[1], "/")
				s.MediaPort, _ = strconv.Atoi(p)
			}
		default:
			s.Other = append(s.Other, ln)
		}
	}
	return s, true
}

// URIHostPort extrai "host[:porta]" de um valor com URI SIP (ex.: Contact).
func URIHostPort(v string) string {
	i := strings.Index(v, "sip:")
	if i < 0 {
		if i = strings.Index(v, "sips:"); i < 0 {
			return ""
		}
		i++
	}
	rest := v[i+4:]
	if at := strings.IndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if end := strings.IndexAny(rest, ";>?"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

// SplitHostPort separa "host:porta" tolerando ausência de porta.
func SplitHostPort(hp string) (string, string) {
	if h, p, err := net.SplitHostPort(hp); err == nil {
		return h, p
	}
	return hp, ""
}
