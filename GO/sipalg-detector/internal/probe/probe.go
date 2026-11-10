// Package probe executa os testes contra o servidor e monta o relatório.
package probe

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"sipalg-detector/internal/analyze"
	"sipalg-detector/internal/sipmsg"
)

const maxTCPMessage = 65535 // limite generoso de leitura por mensagem SIP via TCP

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
	TCP         bool // também testa a porta SIP via TCP (sinal cruzado; ver runTCP)
}

// Run testa a porta SIP e a de controle em paralelo e devolve o relatório com o veredito.
func Run(cfg Config) (*analyze.Report, error) {
	if cfg.Port == cfg.ControlPort {
		return nil, errors.New("porta SIP e porta de controle devem ser diferentes")
	}
	var sip, ctl analyze.PortResult
	var sipErr, ctlErr error
	if cfg.LocalPort > 0 {
		// Porta local fixa: as duas goroutines tentariam dar bind no mesmo
		// LocalPort simultaneamente e a segunda falha com "address already
		// in use". Roda sequencial para preservar a porta de origem pedida.
		sip, sipErr = runPort(cfg, "SIP", cfg.Port)
		if sipErr == nil {
			ctl, ctlErr = runPort(cfg, "Controle", cfg.ControlPort)
		}
	} else {
		wg := &sync.WaitGroup{}
		wg.Add(2)
		go func() {
			defer wg.Done()
			sip, sipErr = runPort(cfg, "SIP", cfg.Port)
		}()
		go func() {
			defer wg.Done()
			ctl, ctlErr = runPort(cfg, "Controle", cfg.ControlPort)
		}()
		wg.Wait()
	}
	if sipErr != nil {
		return nil, sipErr
	}
	if ctlErr != nil {
		return nil, ctlErr
	}
	r := analyze.BuildReport(cfg.Host, sip, ctl)
	if cfg.TCP {
		analyze.AttachTCP(&r, runTCP(cfg))
	}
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
			if perr != nil {
				tr.Error = fmt.Sprintf("recebeu %d byte(s) que nao parseiam como SIP: %v (pacote corrompido no caminho?)", n, perr)
				continue
			}
			if !resp.IsResponse() || resp.CallID() != msg.CallID() {
				continue
			}
			tr.Error = ""
			evaluate(&tr, resp, conn.RemoteAddr().(*net.UDPAddr).IP.String())
			return tr
		}
	}
	return tr
}

// evaluate compara ida (enviado x X-Rx-B64) e volta (campos da resposta x o que o servidor recebeu).
// expectedHost é o IP real do servidor (resolvido/conectado), usado como
// referência conhecida para pegar reescritas consistentes no caminho de volta.
func evaluate(tr *analyze.TestResult, resp *sipmsg.Message, expectedHost string) {
	tr.Responded = true
	tr.SeenFrom = resp.Get("x-seen-from")

	rxRaw, err := base64.StdEncoding.DecodeString(resp.Get("x-rx-b64"))
	if err != nil || len(rxRaw) == 0 {
		tr.Findings = append(tr.Findings, analyze.Finding{
			Direction: analyze.Inbound, Kind: analyze.RxMissing,
			Header: "X-Rx-B64", Detail: "resposta sem cópia do pacote recebido (removida no caminho ou servidor incompatível); comparando resposta diretamente com o que foi enviado, sem confirmação do servidor",
		})
		// Fallback: sem X-Rx-B64 não dá pra confirmar o que o servidor viu, mas
		// ainda dá pra comparar a resposta com o que foi enviado (sinal mais fraco,
		// mas melhor que desistir da análise).
		if sent, perr := sipmsg.Parse(tr.SentRaw); perr == nil {
			tr.Findings = append(tr.Findings, analyze.CheckInbound(resp, sent, expectedHost)...)
		}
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
		tr.Findings = append(tr.Findings, analyze.CheckInbound(resp, rx, expectedHost)...)
	}
}

// ---------------------------------------------------------------- TCP (sinal cruzado)

// runTCP roda REGISTER+INVITE por TCP na mesma porta SIP, numa única conexão.
// Serve de sinal cruzado: muitos roteadores só aplicam SIP ALG em UDP, então
// TCP intacto enquanto UDP vem alterado reforça bastante a confiança no
// veredito. Se o servidor não aceitar TCP nessa porta — comum fora do
// próprio daemon deste projeto — não é erro: Tested fica false e o
// resultado não entra no veredito (ver analyze.AttachTCP).
func runTCP(cfg Config) analyze.TCPCheck {
	res := analyze.TCPCheck{Port: analyze.PortResult{Name: "SIP (TCP)", Port: cfg.Port}}
	raddr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	rawConn, err := net.DialTimeout("tcp4", raddr, cfg.Timeout)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	conn := rawConn.(*net.TCPConn)
	defer conn.Close()
	res.Tested = true

	local := conn.LocalAddr().(*net.TCPAddr)
	res.Port.Local = local.String()
	expectedHost := conn.RemoteAddr().(*net.TCPAddr).IP.String()

	params := sipmsg.Params{LocalIP: local.IP.String(), LocalPort: local.Port, Domain: cfg.Host, Version: cfg.Version, Transport: "TCP"}
	r := bufio.NewReader(conn)
	steps := []struct {
		name  string
		build func() *sipmsg.Message
	}{{"REGISTER", params.BuildRegister}, {"INVITE", params.BuildInvite}}
	for _, s := range steps {
		tr := exchangeTCP(conn, r, cfg, s.name, s.build(), expectedHost)
		res.Port.Tests = append(res.Port.Tests, tr)
	}
	return res
}

// exchangeTCP envia msg numa conexão TCP já aberta e lê a resposta (framing
// por Content-Length). Sem retransmissão própria: TCP já garante entrega;
// se a conexão quebrar, a troca fica marcada sem resposta.
func exchangeTCP(conn *net.TCPConn, r *bufio.Reader, cfg Config, name string, msg *sipmsg.Message, expectedHost string) analyze.TestResult {
	raw := msg.Bytes()
	tr := analyze.TestResult{Name: name, SentRaw: raw, Findings: []analyze.Finding{}, Attempts: 1}

	conn.SetWriteDeadline(time.Now().Add(cfg.Timeout))
	if _, err := conn.Write(raw); err != nil {
		tr.Error = err.Error()
		return tr
	}
	for {
		conn.SetReadDeadline(time.Now().Add(cfg.Timeout))
		respRaw, err := sipmsg.ReadStreamMessage(r, maxTCPMessage)
		if err != nil {
			tr.Error = err.Error()
			return tr
		}
		resp, perr := sipmsg.Parse(respRaw)
		if perr != nil {
			tr.Error = fmt.Sprintf("recebeu bytes que não parseiam como SIP: %v", perr)
			return tr
		}
		if !resp.IsResponse() || resp.CallID() != msg.CallID() {
			continue // não deveria ocorrer numa troca síncrona, mas por segurança
		}
		tr.Error = ""
		evaluate(&tr, resp, expectedHost)
		return tr
	}
}
