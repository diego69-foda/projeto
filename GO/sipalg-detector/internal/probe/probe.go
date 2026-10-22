// Package probe executa os testes contra o servidor e monta o relatório.
package probe

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"sipalg-detector/internal/analyze"
	"sipalg-detector/internal/sipmsg"
)

type Config struct {
	Host        string
	Port        int // porta SIP (padrão 5060)
	ControlPort int // porta de controle (padrão 15060)
	LocalPort   int // 0 = efêmera
	Timeout     time.Duration
	Retries     int
	Repeat      int           // REGISTERs extras de consistência por porta
	Pause       time.Duration // intervalo entre envios
	Version     string
}

// Run testa a porta SIP e a de controle e devolve o relatório com o veredito.
func Run(cfg Config) (*analyze.Report, error) {
	if cfg.Port == cfg.ControlPort {
		return nil, errors.New("porta SIP e porta de controle devem ser diferentes")
	}
	sip, err := runPort(cfg, "SIP", cfg.Port)
	if err != nil {
		return nil, err
	}
	ctl, err := runPort(cfg, "Controle", cfg.ControlPort)
	if err != nil {
		return nil, err
	}
	r := analyze.BuildReport(cfg.Host, sip, ctl)
	return &r, nil
}

func runPort(cfg Config, name string, port int) (analyze.PortResult, error) {
	pr := analyze.PortResult{Name: name, Port: port}
	raddr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(cfg.Host, strconv.Itoa(port)))
	if err != nil {
		return pr, fmt.Errorf("resolvendo %s:%d: %w", cfg.Host, port, err)
	}
	var laddr *net.UDPAddr
	if cfg.LocalPort > 0 {
		laddr = &net.UDPAddr{Port: cfg.LocalPort}
	}
	// DialUDP faz o connect(): o SO escolhe IP e porta locais reais, lidos por LocalAddr().
	conn, err := net.DialUDP("udp4", laddr, raddr)
	if err != nil {
		return pr, fmt.Errorf("abrindo socket UDP para %s: %w", raddr, err)
	}
	defer conn.Close()

	local := conn.LocalAddr().(*net.UDPAddr)
	if local.IP == nil || local.IP.IsUnspecified() {
		return pr, fmt.Errorf("não foi possível determinar o IP local para %s", raddr)
	}
	pr.Local = local.String()

	params := sipmsg.Params{LocalIP: local.IP.String(), LocalPort: local.Port, Domain: cfg.Host, Version: cfg.Version}
	type step struct {
		name  string
		build func() *sipmsg.Message
	}
	steps := []step{{"REGISTER", params.BuildRegister}, {"INVITE", params.BuildInvite}}
	for i := 1; i <= cfg.Repeat; i++ {
		steps = append(steps, step{fmt.Sprintf("REGISTER #%d", i), params.BuildRegister})
	}

	for i, s := range steps {
		if i > 0 && cfg.Pause > 0 {
			time.Sleep(cfg.Pause)
		}
		tr := exchange(conn, cfg, s.name, s.build())
		if pr.NAT == nil && tr.SeenFrom != "" {
			pr.NAT = analyze.DetectNAT(local, tr.SeenFrom)
		}
		pr.Tests = append(pr.Tests, tr)
	}
	return pr, nil
}

// exchange envia msg e espera a resposta com o mesmo Call-ID (descartando datagramas alheios).
func exchange(conn *net.UDPConn, cfg Config, name string, msg *sipmsg.Message) analyze.TestResult {
	raw := msg.Bytes()
	tr := analyze.TestResult{Name: name, SentRaw: raw, Findings: []analyze.Finding{}}
	buf := make([]byte, 65535)

	for attempt := 0; attempt <= cfg.Retries; attempt++ {
		tr.Attempts++
		if _, err := conn.Write(raw); err != nil {
			tr.Error = err.Error()
			continue
		}
		conn.SetReadDeadline(time.Now().Add(cfg.Timeout))
		for {
			n, err := conn.Read(buf)
			if err != nil {
				var ne net.Error
				if !(errors.As(err, &ne) && ne.Timeout()) {
					tr.Error = err.Error() // ex.: ICMP port unreachable
				}
				break // próxima tentativa
			}
			resp, perr := sipmsg.Parse(buf[:n])
			if perr != nil || !resp.IsResponse() || resp.CallID() != msg.CallID() {
				continue
			}
			tr.Error = ""
			evaluate(&tr, resp)
			return tr
		}
	}
	return tr
}

// evaluate compara ida (enviado x X-Rx-B64) e volta (campos da resposta x o que o servidor recebeu).
func evaluate(tr *analyze.TestResult, resp *sipmsg.Message) {
	tr.Responded = true
	tr.SeenFrom = resp.Get("x-seen-from")

	rxRaw, err := base64.StdEncoding.DecodeString(resp.Get("x-rx-b64"))
	if err != nil || len(rxRaw) == 0 {
		tr.Findings = append(tr.Findings, analyze.Finding{
			Direction: analyze.Inbound, Kind: analyze.RxMissing,
			Header: "X-Rx-B64", Detail: "resposta sem cópia do pacote recebido (removida no caminho ou servidor incompatível)",
		})
		return
	}
	tr.RxRaw = rxRaw
	tr.Identical = bytes.Equal(tr.SentRaw, rxRaw)

	out, err := analyze.DiffOutbound(tr.SentRaw, rxRaw)
	if err != nil {
		tr.Error = err.Error()
		return
	}
	tr.Findings = append(tr.Findings, out...)

	if rx, err := sipmsg.Parse(rxRaw); err == nil {
		tr.Findings = append(tr.Findings, analyze.CheckInbound(resp, rx)...)
	}
}
