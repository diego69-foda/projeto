// Package analyze compara mensagens SIP, gera findings e emite o veredito.
package analyze

import (
	"bytes"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"sipalg-detector/internal/sipmsg"
)

type Direction string

const (
	Outbound Direction = "outbound" // cliente -> servidor
	Inbound  Direction = "inbound"  // servidor -> cliente
)

type Kind string

const (
	ViaSentByChanged     Kind = "ViaSentByChanged"
	ViaParamAdded        Kind = "ViaParamAdded"
	ContactChanged       Kind = "ContactChanged"
	SDPConnAddrChanged   Kind = "SDPConnAddrChanged"
	SDPOriginAddrChanged Kind = "SDPOriginAddrChanged"
	SDPMediaPortChanged  Kind = "SDPMediaPortChanged"
	HeaderRemoved        Kind = "HeaderRemoved"
	HeaderAdded          Kind = "HeaderAdded"
	HeaderValueChanged   Kind = "HeaderValueChanged"
	HeaderReordered      Kind = "HeaderReordered"
	BodyLengthChanged    Kind = "BodyLengthChanged"
	BodyChanged          Kind = "BodyChanged"
	RxMissing            Kind = "RxMissing"
)

// Strong indica reescrita de endereço/porta: a assinatura típica de um SIP ALG.
//
// ViaParamAdded (received=/rport=) fica de fora de propósito: preencher esses
// parâmetros é comportamento padrão de RFC 3581 de qualquer servidor SIP
// compatível quando detecta NAT na origem — acontece em qualquer cliente
// atrás de NAT, com ou sem ALG no caminho. Não é sinal de ALG, é sinal de NAT
// (ver DetectNAT). Tratar como forte gera falso positivo garantido em redes
// NATeadas sem ALG, especialmente no fallback sem X-Rx-B64 (probe.go), onde
// a resposta é comparada direto com o enviado.
func (k Kind) Strong() bool {
	switch k {
	case ViaSentByChanged, ContactChanged,
		SDPConnAddrChanged, SDPOriginAddrChanged, SDPMediaPortChanged:
		return true
	}
	return false
}

// Finding descreve uma diferença. Sent é o valor de referência (enviado/esperado).
type Finding struct {
	Direction Direction `json:"direction"`
	Kind      Kind      `json:"kind"`
	Strong    bool      `json:"strong"`
	Header    string    `json:"header,omitempty"`
	Detail    string    `json:"detail"`
	Sent      string    `json:"sent,omitempty"`
	Received  string    `json:"received,omitempty"`
}

func newFinding(d Direction, k Kind, hdr, detail, sent, recv string) Finding {
	return Finding{Direction: d, Kind: k, Strong: k.Strong(), Header: hdr, Detail: detail, Sent: sent, Received: recv}
}

// DiffOutbound compara o que o cliente enviou com o que o servidor recebeu.
func DiffOutbound(sentRaw, rxRaw []byte) ([]Finding, error) {
	if bytes.Equal(sentRaw, rxRaw) {
		return nil, nil
	}
	sent, err := sipmsg.Parse(sentRaw)
	if err != nil {
		return nil, fmt.Errorf("mensagem enviada inválida: %w", err)
	}
	rx, err := sipmsg.Parse(rxRaw)
	if err != nil {
		return []Finding{newFinding(Outbound, BodyChanged, "", "pacote recebido pelo servidor não é SIP válido: "+err.Error(), "", "")}, nil
	}
	return diffMessages(Outbound, sent, rx), nil
}

type hdrGroup struct {
	display string
	values  []string
}

func groupHeaders(m *sipmsg.Message) (order []string, groups map[string]*hdrGroup) {
	groups = map[string]*hdrGroup{}
	for _, h := range m.Headers {
		c := sipmsg.Canon(h.Name)
		g, ok := groups[c]
		if !ok {
			g = &hdrGroup{display: h.Name}
			groups[c] = g
			order = append(order, c)
		}
		g.values = append(g.values, h.Value)
	}
	return
}

func diffMessages(dir Direction, a, b *sipmsg.Message) []Finding {
	var out []Finding
	if a.StartLine != b.StartLine {
		out = append(out, newFinding(dir, HeaderValueChanged, "start-line", "linha inicial alterada", a.StartLine, b.StartLine))
	}

	orderA, ga := groupHeaders(a)
	orderB, gb := groupHeaders(b)
	clenChanged := false

	for _, c := range orderA {
		ha := ga[c]
		hb, ok := gb[c]
		if !ok {
			out = append(out, newFinding(dir, HeaderRemoved, ha.display, "cabeçalho removido", strings.Join(ha.values, ", "), ""))
			continue
		}
		for i := 0; i < max(len(ha.values), len(hb.values)); i++ {
			switch {
			case i >= len(hb.values):
				out = append(out, newFinding(dir, HeaderRemoved, ha.display, "ocorrência removida", ha.values[i], ""))
			case i >= len(ha.values):
				out = append(out, newFinding(dir, HeaderAdded, ha.display, "ocorrência adicionada", "", hb.values[i]))
			case ha.values[i] != hb.values[i]:
				switch c {
				case "via":
					out = append(out, diffVia(dir, ha.values[i], hb.values[i])...)
				case "contact":
					out = append(out, diffContact(dir, ha.values[i], hb.values[i]))
				case "content-length":
					clenChanged = true
				default:
					out = append(out, newFinding(dir, HeaderValueChanged, ha.display, "valor alterado", ha.values[i], hb.values[i]))
				}
			}
		}
	}
	for _, c := range orderB {
		if _, ok := ga[c]; !ok {
			out = append(out, newFinding(dir, HeaderAdded, gb[c].display, "cabeçalho adicionado", "", strings.Join(gb[c].values, ", ")))
		}
	}
	if seqA, seqB := common(orderA, gb), common(orderB, ga); !equalStrings(seqA, seqB) {
		out = append(out, newFinding(dir, HeaderReordered, "", "ordem dos cabeçalhos alterada", strings.Join(seqA, ","), strings.Join(seqB, ",")))
	}

	bodyFindings := diffBody(dir, a.Body, b.Body)
	out = append(out, bodyFindings...)
	// Content-Length muda como consequência de qualquer alteração de corpo: só reporta se for inexplicado.
	if clenChanged && len(bodyFindings) == 0 {
		out = append(out, newFinding(dir, BodyLengthChanged, "Content-Length", "Content-Length alterado sem mudança de corpo", a.Get("content-length"), b.Get("content-length")))
	}
	return out
}

// common devolve os nomes de order que também existem em other, preservando a ordem.
func common[V any](order []string, other map[string]V) []string {
	var r []string
	for _, c := range order {
		if _, ok := other[c]; ok {
			r = append(r, c)
		}
	}
	return r
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type viaParam struct {
	val string
	has bool
}

func parseVia(v string) (sentBy string, params map[string]viaParam) {
	params = map[string]viaParam{}
	head, rest, _ := strings.Cut(v, ";")
	if f := strings.Fields(head); len(f) > 0 {
		sentBy = f[len(f)-1]
	}
	for _, p := range strings.Split(rest, ";") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		k, val, _ := strings.Cut(p, "=")
		params[strings.ToLower(k)] = viaParam{val: val, has: true}
	}
	return
}

func diffVia(dir Direction, va, vb string) []Finding {
	var out []Finding
	sa, pa := parseVia(va)
	sb, pb := parseVia(vb)
	if sa != sb {
		out = append(out, newFinding(dir, ViaSentByChanged, "Via", "endereço do Via reescrito", sa, sb))
	}
	keys := map[string]bool{}
	for k := range pa {
		keys[k] = true
	}
	for k := range pb {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		x, y := pa[k], pb[k]
		if x == y {
			continue
		}
		if k == "received" || k == "rport" {
			out = append(out, newFinding(dir, ViaParamAdded, "Via", "parâmetro "+k+" preenchido no caminho", fmtParam(k, x), fmtParam(k, y)))
		} else {
			out = append(out, newFinding(dir, HeaderValueChanged, "Via", "parâmetro "+k+" alterado", fmtParam(k, x), fmtParam(k, y)))
		}
	}
	if len(out) == 0 {
		out = append(out, newFinding(dir, HeaderValueChanged, "Via", "valor alterado", va, vb))
	}
	return out
}

func fmtParam(k string, p viaParam) string {
	switch {
	case !p.has:
		return "(ausente)"
	case p.val == "":
		return k
	}
	return k + "=" + p.val
}

func diffContact(dir Direction, va, vb string) Finding {
	ha, hb := sipmsg.URIHostPort(va), sipmsg.URIHostPort(vb)
	if ha != hb {
		return newFinding(dir, ContactChanged, "Contact", "endereço do Contact reescrito", ha, hb)
	}
	return newFinding(dir, HeaderValueChanged, "Contact", "valor alterado", va, vb)
}

func diffBody(dir Direction, a, b string) []Finding {
	if a == b {
		return nil
	}
	sa, okA := sipmsg.ParseSDP(a)
	sb, okB := sipmsg.ParseSDP(b)
	switch {
	case okA && !okB:
		return []Finding{newFinding(dir, BodyChanged, "SDP", "SDP removido ou corrompido", "", "")}
	case !okA && okB:
		return []Finding{newFinding(dir, BodyChanged, "SDP", "SDP adicionado", "", "")}
	case !okA && !okB:
		return []Finding{newFinding(dir, BodyChanged, "corpo", "corpo alterado", "", "")}
	}
	var out []Finding
	if sa.ConnAddr != sb.ConnAddr {
		out = append(out, newFinding(dir, SDPConnAddrChanged, "SDP c=", "IP de mídia (c=) reescrito", sa.ConnAddr, sb.ConnAddr))
	}
	if sa.OriginAddr != sb.OriginAddr {
		out = append(out, newFinding(dir, SDPOriginAddrChanged, "SDP o=", "IP de origem (o=) reescrito", sa.OriginAddr, sb.OriginAddr))
	}
	if sa.MediaPort != sb.MediaPort {
		out = append(out, newFinding(dir, SDPMediaPortChanged, "SDP m=", "porta RTP (m=) reescrita", strconv.Itoa(sa.MediaPort), strconv.Itoa(sb.MediaPort)))
	}
	if !equalStrings(sa.Other, sb.Other) {
		out = append(out, newFinding(dir, BodyChanged, "SDP", "outras linhas do SDP alteradas", strings.Join(sa.Other, " | "), strings.Join(sb.Other, " | ")))
	}
	return out
}

// CheckInbound valida a resposta do servidor contra o que ele disse ter recebido (rx).
// O servidor copia Via/From/To/Call-ID/CSeq sem alterar; qualquer diferença veio do caminho.
// expectedHost (pode ser "") é o IP real do servidor: serve de referência
// conhecida para pegar o caso em que Contact e SDP são reescritos juntos,
// de forma consistente, para o mesmo endereço errado — a checagem de
// coerência interna (abaixo) não enxerga esse caso porque os dois concordam
// entre si, só não com a realidade.
func CheckInbound(resp, rx *sipmsg.Message, expectedHost string) []Finding {
	var out []Finding
	rv, pv := rx.GetAll("via"), resp.GetAll("via")
	for i := 0; i < max(len(rv), len(pv)); i++ {
		switch {
		case i >= len(pv):
			out = append(out, newFinding(Inbound, HeaderRemoved, "Via", "Via removido na resposta", rv[i], ""))
		case i >= len(rv):
			out = append(out, newFinding(Inbound, HeaderAdded, "Via", "Via adicionado na resposta", "", pv[i]))
		case rv[i] != pv[i]:
			out = append(out, diffVia(Inbound, rv[i], pv[i])...)
		}
	}
	for _, h := range []string{"From", "Call-ID", "CSeq"} {
		if e, g := rx.Get(h), resp.Get(h); e != g {
			out = append(out, newFinding(Inbound, HeaderValueChanged, h, "valor alterado na resposta", e, g))
		}
	}
	if e, g := rx.Get("to"), resp.Get("to"); !strings.HasPrefix(g, e) {
		out = append(out, newFinding(Inbound, HeaderValueChanged, "To", "valor alterado na resposta", e, g))
	}
	if cl := resp.Get("content-length"); cl != strconv.Itoa(len(resp.Body)) {
		out = append(out, newFinding(Inbound, BodyLengthChanged, "Content-Length", "Content-Length não bate com o corpo da resposta", strconv.Itoa(len(resp.Body)), cl))
	}
	// Contact anunciado na resposta: se o host não bate com o endereço real
	// do servidor, algo no caminho reescreveu — vale mesmo sem SDP (ex.: REGISTER).
	if expectedHost != "" {
		if c := resp.Get("contact"); c != "" {
			if host, _ := sipmsg.SplitHostPort(sipmsg.URIHostPort(c)); host != "" && host != expectedHost {
				out = append(out, newFinding(Inbound, ContactChanged, "Contact", "endereço do Contact não é o do servidor real", expectedHost, host))
			}
		}
	}
	// Coerência interna Contact x SDP (o cliente não conhece o IP anunciado pelo servidor).
	if sdp, ok := sipmsg.ParseSDP(resp.Body); ok {
		if sdp.OriginAddr != sdp.ConnAddr {
			out = append(out, newFinding(Inbound, SDPOriginAddrChanged, "SDP o=", "o= diverge de c= na resposta", sdp.ConnAddr, sdp.OriginAddr))
		}
		contactDiverges := false
		if c := resp.Get("contact"); c != "" {
			host, _ := sipmsg.SplitHostPort(sipmsg.URIHostPort(c))
			if host != sdp.ConnAddr {
				contactDiverges = true
				out = append(out, newFinding(Inbound, SDPConnAddrChanged, "SDP c=", "c= diverge do Contact na resposta", host, sdp.ConnAddr))
			}
		}
		// Contact e SDP podem ter sido reescritos juntos, para o mesmo
		// endereço errado: coerentes entre si, mas nenhum dos dois é o
		// servidor real. A checagem acima não pega esse caso; compara com
		// o valor conhecido só quando a coerência interna não já explicou a diferença.
		if !contactDiverges && expectedHost != "" && sdp.ConnAddr != "" && sdp.ConnAddr != expectedHost {
			out = append(out, newFinding(Inbound, SDPConnAddrChanged, "SDP c=", "c= não é o endereço real do servidor (reescrito no caminho)", expectedHost, sdp.ConnAddr))
		}
	}
	return out
}

// ---------------------------------------------------------------- NAT

type NATInfo struct {
	Local         string `json:"local"`
	Seen          string `json:"seen_by_server"`
	Translated    bool   `json:"translated"`
	PortPreserved bool   `json:"port_preserved"`
}

// DetectNAT compara o endereço local com o que o servidor viu (informativo; NAT != ALG).
func DetectNAT(local *net.UDPAddr, seenFrom string) *NATInfo {
	host, port, err := net.SplitHostPort(seenFrom)
	if err != nil {
		return nil
	}
	n := &NATInfo{Local: local.String(), Seen: seenFrom}
	n.PortPreserved = port == strconv.Itoa(local.Port)
	n.Translated = host != local.IP.String() || !n.PortPreserved
	return n
}
