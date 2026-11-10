// Package server implementa o servidor de eco opaco usado pelo detector.
package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"sipalg-detector/internal/sipmsg"
)

const MaxDatagram = 2048

type Config struct {
	Advertise   string  // IP opcional anunciado em Contact/SDP
	Rate        float64 // pacotes/s por IP de origem (default 20)
	Burst       float64 // rajada máxima por IP (default 40)
	GlobalRate  float64 // pacotes/s agregado, todas as origens (default 200)
	GlobalBurst float64 // rajada máxima agregada (default 400)
	Logf        func(format string, args ...any)
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Handler transforma um datagrama recebido na resposta a enviar (ou nil para ignorar).
type Handler struct {
	cfg       Config
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
	global    *bucket
}

func NewHandler(cfg Config) *Handler {
	if cfg.Rate <= 0 {
		cfg.Rate = 20
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 40
	}
	if cfg.GlobalRate <= 0 {
		cfg.GlobalRate = 200
	}
	if cfg.GlobalBurst <= 0 {
		cfg.GlobalBurst = 400
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	// last fica no zero-value (não usa time.Now()): o bucket global só é
	// tocado dentro de allow(), que sempre recebe o "now" do chamador — usar
	// o relógio de parede aqui criaria inconsistência com testes/chamadas
	// que usam um "now" diferente do relógio real.
	return &Handler{
		cfg:     cfg,
		buckets: map[string]*bucket{},
		global:  &bucket{tokens: cfg.GlobalBurst},
	}
}

// refill repõe tokens no bucket conforme o tempo decorrido e consome um.
// Devolve false (sem consumir) se não houver tokens suficientes.
func refill(b *bucket, rate, burst float64, now time.Time) bool {
	b.tokens = min(burst, b.tokens+now.Sub(b.last).Seconds()*rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// allow combina duas camadas de token bucket: uma agregada (todas as origens,
// segunda defesa contra spoofing de IP distribuído) e uma por IP de origem.
// Nega se qualquer uma das duas estiver sem tokens. Remove entradas por-IP
// ociosas para não vazar memória; o bucket global nunca é removido.
func (h *Handler) allow(ip string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(h.lastSweep) > 30*time.Second {
		for k, b := range h.buckets {
			if now.Sub(b.last) > time.Minute {
				delete(h.buckets, k)
			}
		}
		h.lastSweep = now
	}
	if !refill(h.global, h.cfg.GlobalRate, h.cfg.GlobalBurst, now) {
		return false
	}
	b, ok := h.buckets[ip]
	if !ok {
		b = &bucket{tokens: h.cfg.Burst, last: now}
		h.buckets[ip] = b
	}
	return refill(b, h.cfg.Rate, h.cfg.Burst, now)
}

// Respond valida o datagrama e monta o 200 OK. Devolve nil se deve ser ignorado.
// src é genérico (net.Addr) para servir UDP e TCP com a mesma lógica.
func (h *Handler) Respond(raw []byte, src net.Addr, localPort int, now time.Time) []byte {
	if len(raw) > MaxDatagram {
		return nil
	}
	req, err := sipmsg.Parse(raw)
	if err != nil || req.IsResponse() {
		return nil
	}
	if !strings.HasPrefix(req.Get("user-agent"), sipmsg.UserAgentPrefix) ||
		req.CallID() == "" || len(req.GetAll("via")) == 0 {
		return nil
	}
	srcIP, _ := sipmsg.SplitHostPort(src.String())
	if !h.allow(srcIP, now) {
		h.cfg.Logf("rate limit: %s", srcIP)
		return nil
	}

	resp := &sipmsg.Message{StartLine: "SIP/2.0 200 OK"}
	for _, v := range req.GetAll("via") {
		resp.Add("Via", v)
	}
	resp.Add("From", req.Get("from"))
	to := req.Get("to")
	if !strings.Contains(to, "tag=") {
		to += ";tag=" + sipmsg.RandHex(4)
	}
	resp.Add("To", to)
	resp.Add("Call-ID", req.CallID())
	resp.Add("CSeq", req.Get("cseq"))
	resp.Add("X-Seen-From", src.String())
	resp.Add("X-Seen-On", strconv.Itoa(localPort))
	resp.Add("X-Rx-B64", base64.StdEncoding.EncodeToString(raw))

	body, ctype := "", ""
	if adv := h.cfg.Advertise; adv != "" {
		resp.Add("Contact", fmt.Sprintf("<sip:echo@%s:%d>", adv, localPort))
		if req.Method() == "INVITE" {
			body, ctype = sipmsg.BuildSDP(adv, localPort+2), "application/sdp"
		}
	}
	resp.SetBody(ctype, body)
	h.cfg.Logf("%s de %s na porta %d (%d bytes)", req.Method(), src, localPort, len(raw))
	return resp.Bytes()
}

// Serve atende uma porta até ctx ser cancelado.
func Serve(ctx context.Context, conn *net.UDPConn, h *Handler) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-stop:
		}
	}()

	localPort := conn.LocalAddr().(*net.UDPAddr).Port
	buf := make([]byte, MaxDatagram+1)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			// No Windows, ICMP "port unreachable" de respostas anteriores chega como erro de leitura: ignorar.
			continue
		}
		if resp := h.Respond(buf[:n], src, localPort, time.Now()); resp != nil {
			if _, err := conn.WriteToUDP(resp, src); err != nil {
				h.cfg.Logf("erro ao responder a %s: %v", src, err)
			}
		}
	}
}

const tcpIdleTimeout = 10 * time.Second

// ServeTCP atende uma porta TCP até ctx ser cancelado. TCP não tem fronteira
// de datagrama como UDP: cada conexão pode trazer uma ou mais mensagens SIP
// sequenciais, delimitadas por Content-Length (sipmsg.ReadStreamMessage).
func ServeTCP(ctx context.Context, ln *net.TCPListener, h *Handler) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			ln.Close()
		case <-stop:
		}
	}()

	localPort := ln.Addr().(*net.TCPAddr).Port
	for {
		conn, err := ln.AcceptTCP()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			continue
		}
		go serveTCPConn(conn, h, localPort)
	}
}

func serveTCPConn(conn *net.TCPConn, h *Handler, localPort int) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		conn.SetReadDeadline(time.Now().Add(tcpIdleTimeout))
		raw, err := sipmsg.ReadStreamMessage(r, MaxDatagram)
		if err != nil {
			return // EOF, timeout ou mensagem malformada/grande demais: fecha a conexão
		}
		resp := h.Respond(raw, conn.RemoteAddr(), localPort, time.Now())
		if resp == nil {
			continue
		}
		conn.SetWriteDeadline(time.Now().Add(tcpIdleTimeout))
		if _, err := conn.Write(resp); err != nil {
			return
		}
	}
}
