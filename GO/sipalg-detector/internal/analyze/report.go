package analyze

import (
	"fmt"
	"strings"
)

// TestResult é o resultado de uma troca (um REGISTER ou INVITE) numa porta.
type TestResult struct {
	Name      string    `json:"name"`
	Responded bool      `json:"responded"`
	Attempts  int       `json:"attempts"`
	Identical bool      `json:"identical"` // bytes recebidos pelo servidor == enviados
	Findings  []Finding `json:"findings"`
	Error     string    `json:"error,omitempty"`
	SeenFrom  string    `json:"seen_from,omitempty"`
	// Hex dumps no modo verbose; não entram no JSON.
	SentRaw []byte `json:"-"`
	RxRaw   []byte `json:"-"`
}

// PortResult agrega os testes de uma porta de destino.
type PortResult struct {
	Name  string       `json:"name"` // "SIP" ou "Controle"
	Port  int          `json:"port"`
	Local string       `json:"local"`
	NAT   *NATInfo     `json:"nat,omitempty"`
	Tests []TestResult `json:"tests"`
}

func (p PortResult) responded() (ok, lost int) {
	for _, t := range p.Tests {
		if t.Responded {
			ok++
		} else {
			lost++
		}
	}
	return
}

func (p PortResult) hasStrong() bool {
	for _, t := range p.Tests {
		for _, f := range t.Findings {
			if f.Strong {
				return true
			}
		}
	}
	return false
}

func (p PortResult) hasFindings() bool {
	for _, t := range p.Tests {
		if len(t.Findings) > 0 {
			return true
		}
	}
	return false
}

// Inconsistent: parte das respostas veio alterada e parte não (ex.: pinhole expirando).
func (p PortResult) Inconsistent() bool {
	mod, clean := 0, 0
	for _, t := range p.Tests {
		if !t.Responded {
			continue
		}
		if len(t.Findings) > 0 {
			mod++
		} else {
			clean++
		}
	}
	return mod > 0 && clean > 0
}

type Verdict string

const (
	Clean               Verdict = "CLEAN"
	ALGDetected         Verdict = "ALG_DETECTED"
	ALGDetectedAllPorts Verdict = "ALG_DETECTED_ALL_PORTS"
	Suspect             Verdict = "SUSPECT"
	Inconclusive        Verdict = "INCONCLUSIVE"
)

func (v Verdict) ExitCode() int {
	switch v {
	case Clean:
		return 0
	case ALGDetected, ALGDetectedAllPorts:
		return 1
	}
	return 2
}

type Report struct {
	Target       string     `json:"target"`
	SIP          PortResult `json:"sip"`
	Control      PortResult `json:"control"`
	TCP          TCPCheck   `json:"tcp"`
	Verdict      Verdict    `json:"verdict"`
	Reason       string     `json:"reason"`
	Inconsistent bool       `json:"inconsistent"`
	ExitCode     int        `json:"exit_code"`
}

// TCPCheck é o resultado do teste cruzado por TCP na mesma porta SIP: sinal
// adicional, nunca decide o veredito por si só (muitos servidores não
// aceitam SIP por TCP e isso não quer dizer nada sobre ALG). Tested=false
// com Error preenchido significa "não deu pra testar", não "limpo".
type TCPCheck struct {
	Tested bool       `json:"tested"`
	Error  string     `json:"error,omitempty"`
	Port   PortResult `json:"port"`
}

// BuildReport aplica as regras de veredito (sem score numérico).
func BuildReport(target string, sip, ctl PortResult) Report {
	r := Report{Target: target, SIP: sip, Control: ctl, Inconsistent: sip.Inconsistent()}
	r.Verdict, r.Reason = judge(sip, ctl)
	r.ExitCode = r.Verdict.ExitCode()
	return r
}

// AttachTCP anexa o resultado do teste cruzado por TCP ao relatório. TCP
// nunca muda Verdict/ExitCode (não há garantia de que o servidor alvo aceite
// SIP por TCP) — só enriquece o motivo quando dá um sinal adicional útil.
func AttachTCP(r *Report, tcp TCPCheck) {
	r.TCP = tcp
	if !tcp.Tested {
		return
	}
	sipStrong, tcpStrong := r.SIP.hasStrong(), tcp.Port.hasStrong()
	switch {
	case sipStrong && !tcpStrong:
		r.Reason += "; TCP na mesma porta chegou intacto, reforça SIP ALG (comum roteador só agir no UDP)"
	case sipStrong && tcpStrong:
		r.Reason += "; TCP na mesma porta também veio alterado: inspeção mais agressiva, não só UDP"
	case !sipStrong && tcpStrong:
		r.Reason += "; atenção: TCP veio alterado mesmo com UDP limpo (incomum, vale investigar)"
	}
}

func judge(sip, ctl PortResult) (Verdict, string) {
	sipOK, sipLost := sip.responded()
	ctlOK, ctlLost := ctl.responded()
	switch {
	case sipOK == 0 && ctlOK == 0:
		return Inconclusive, "nenhuma resposta do servidor em nenhuma das portas: servidor inacessível ou UDP bloqueado; nada a concluir"
	case sipOK == 0:
		return Suspect, fmt.Sprintf("porta %d sem resposta enquanto a de controle (%d) responde: ALG ou firewall descartando SIP; não dá para distinguir", sip.Port, ctl.Port)
	}
	sipStrong, ctlStrong := sip.hasStrong(), ctl.hasStrong()
	switch {
	case sipStrong && ctlStrong:
		return ALGDetectedAllPorts, "endereços reescritos em ambas as portas: inspeção em qualquer porta UDP ou middlebox agressivo"
	case sipStrong:
		return ALGDetected, fmt.Sprintf("endereços reescritos só na porta %d (controle %d intacta): SIP ALG ativo", sip.Port, ctl.Port)
	case ctlStrong:
		return Inconclusive, "controle alterado e porta SIP intacta: comportamento incomum"
	case sip.hasFindings():
		return Suspect, "pacotes SIP alterados sem reescrita de endereço (cabeçalhos/corpo)"
	case sipLost > 0 && ctlLost == 0 && ctlOK > 0:
		return Suspect, fmt.Sprintf("%d teste(s) sem resposta apenas na porta %d; o controle respondeu tudo", sipLost, sip.Port)
	case sipLost > 0 && ctlLost > 0:
		return Suspect, fmt.Sprintf("perda de pacotes nas duas portas (SIP: %d ok / %d perdido(s); controle: %d ok / %d perdido(s)): resultado parcial, não dá para confirmar rede limpa", sipOK, sipLost, ctlOK, ctlLost)
	}
	return Clean, "pacotes SIP chegaram intactos nas duas portas"
}

// ---------------------------------------------------------------- saída humana

func (f Finding) String() string {
	hdr := f.Header
	if hdr == "" {
		hdr = string(f.Kind)
	}
	switch {
	case f.Sent != "" || f.Received != "":
		return fmt.Sprintf("%s: %s -> %s  (%s)", hdr, orDash(f.Sent), orDash(f.Received), f.Kind)
	}
	return fmt.Sprintf("%s: %s  (%s)", hdr, f.Detail, f.Kind)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func firstDiff(a, b []byte) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// HexDump formata até max bytes em hexadecimal, 16 por linha.
func HexDump(b []byte, max int) string {
	var sb strings.Builder
	for i := 0; i < len(b) && i < max; i++ {
		if i > 0 && i%16 == 0 {
			sb.WriteString("\n                  ")
		}
		fmt.Fprintf(&sb, "%02x ", b[i])
	}
	if len(b) > max {
		fmt.Fprintf(&sb, "... (+%d bytes)", len(b)-max)
	}
	return strings.TrimRight(sb.String(), " ")
}

// WriteHuman imprime o relatório em PT-BR, marcadores ASCII; o console Windows é configurado para UTF-8 no main.
func (r Report) WriteHuman(w interface{ Write([]byte) (int, error) }, verbose bool) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	line := strings.Repeat("=", 61)
	p("%s\n  SIP ALG DETECTOR - alvo: %s\n%s\n", line, r.Target, line)
	for _, pr := range []PortResult{r.SIP, r.Control} {
		writePortResult(p, pr, verbose)
	}
	switch {
	case r.TCP.Tested:
		p("\nTCP (mesma porta SIP, %d): %s\n", r.TCP.Port.Port, r.TCP.Port.Local)
		writePortTests(p, r.TCP.Port, verbose)
	case r.TCP.Error != "":
		p("\nTCP (mesma porta SIP): não testado (%s)\n", r.TCP.Error)
	}
	if r.Inconsistent {
		p("\n[!] Comportamento inconsistente na porta SIP: parte dos pacotes foi alterada e parte não (ex.: pinhole expirando).\n")
	}
	p("\n%s\nVEREDITO: %s %s\n  %s\n", strings.Repeat("-", 61), verdictTag(r.Verdict), verdictTitle(r.Verdict), r.Reason)
	if r.Verdict != Clean && r.Verdict != Inconclusive {
		p("\nRecomendações:\n  1. Desative o SIP ALG no roteador (interface web/admin)\n  2. Use uma porta SIP alternativa (ex: 5062, 5070)\n  3. Configure STUN/TURN no cliente SIP\n")
	}
	p("%s\n", line)
}

func writePortResult(p func(string, ...any), pr PortResult, verbose bool) {
	p("\nPorta %s: %d  (socket local %s)\n", pr.Name, pr.Port, pr.Local)
	writePortTests(p, pr, verbose)
	if pr.NAT != nil {
		if pr.NAT.Translated {
			port := "porta remapeada"
			if pr.NAT.PortPreserved {
				port = "porta preservada"
			}
			p("  NAT presente: local %s -> visto pelo servidor como %s (%s). NAT sozinho não é ALG.\n", pr.NAT.Local, pr.NAT.Seen, port)
		} else {
			p("  Sem NAT no caminho (servidor viu %s).\n", pr.NAT.Seen)
		}
	}
}

func writePortTests(p func(string, ...any), pr PortResult, verbose bool) {
	for _, t := range pr.Tests {
		switch {
		case !t.Responded:
			msg := "sem resposta"
			if t.Error != "" {
				msg += " (" + t.Error + ")"
			}
			p("  [?] %-12s %s após %d tentativa(s)\n", t.Name, msg, t.Attempts)
		case len(t.Findings) == 0:
			p("  [OK] %-11s chegou intacto\n", t.Name)
		default:
			p("  [!] %-12s alterado:\n", t.Name)
			for _, f := range t.Findings {
				tag := "fraco"
				if f.Strong {
					tag = "FORTE"
				}
				p("        - [%s/%s] %s\n", f.Direction, tag, f)
			}
		}
		if t.Error != "" && t.Responded {
			p("        ! %s\n", t.Error)
		}
		if verbose && t.RxRaw != nil && !t.Identical {
			i := firstDiff(t.SentRaw, t.RxRaw)
			p("      primeira diferença no byte %d\n", i)
			p("      enviado:  %s\n", HexDump(t.SentRaw[min(i, len(t.SentRaw)):], 32))
			p("      recebido: %s\n", HexDump(t.RxRaw[min(i, len(t.RxRaw)):], 32))
		}
	}
}

func verdictTag(v Verdict) string {
	switch v {
	case Clean:
		return "[OK]"
	case ALGDetected, ALGDetectedAllPorts:
		return "[X]"
	case Suspect:
		return "[!]"
	}
	return "[?]"
}

func verdictTitle(v Verdict) string {
	switch v {
	case Clean:
		return "nenhum SIP ALG detectado"
	case ALGDetected:
		return "SIP ALG ATIVO (apenas na porta SIP)"
	case ALGDetectedAllPorts:
		return "SIP ALG / inspeção ATIVA EM TODAS AS PORTAS"
	case Suspect:
		return "suspeito"
	}
	return "inconclusivo"
}
