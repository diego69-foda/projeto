// sipalg-detector: cliente que detecta SIP ALG comparando o que enviou com o que o servidor recebeu.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"sipalg-detector/internal/probe"
)

const version = "1.0.0"

func parseHost(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() == 0 {
		return "", nil
	}
	host := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("argumento inesperado: %q", fs.Arg(0))
	}
	return host, nil
}

func main() {
	setupConsole()
	fs := flag.NewFlagSet("sipalg-detector", flag.ContinueOnError)
	port := fs.Int("port", 5060, "porta SIP de destino")
	control := fs.Int("control-port", 15060, "porta de controle de destino")
	localPort := fs.Int("local-port", 0, "porta UDP local (0 = efêmera; use 5060 para testar origem 5060)")
	timeout := fs.Duration("timeout", 3*time.Second, "tempo de espera por resposta")
	retries := fs.Int("retries", 1, "retransmissões por teste")
	repeat := fs.Int("repeat", 3, "REGISTERs extras de consistência por porta")
	tcp := fs.Bool("tcp", true, "também testa a porta SIP via TCP (sinal cruzado; não decide o veredito por si só)")
	asJSON := fs.Bool("json", false, "saída em JSON")
	verbose := fs.Bool("v", false, "inclui hex dump dos pacotes")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "uso: sipalg-detector [flags] <host> [flags]\n")
		fs.PrintDefaults()
	}

	args := os.Args[1:]
	host, err := parseHost(fs, args)
	if err != nil || host == "" {
		fs.Usage()
		os.Exit(3)
	}

	report, err := probe.Run(probe.Config{
		Host: host, Port: *port, ControlPort: *control, LocalPort: *localPort,
		Timeout: *timeout, Retries: *retries, Repeat: *repeat, TCP: *tcp,
		Pause: 200 * time.Millisecond, Version: version,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "erro: %v\n", err)
		os.Exit(3)
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(report)
	} else {
		report.WriteHuman(os.Stdout, *verbose)
	}
	os.Exit(report.ExitCode)
}
