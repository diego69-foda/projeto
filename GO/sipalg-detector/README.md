# sipalg-detector

Detecta **SIP ALG** em roteadores/NAT. Reescrita em Go do protótipo em C (`../../C/sipalg-detector`).

## Como funciona
1. O cliente envia REGISTER e INVITE (com SDP) para o servidor, na porta SIP (5060) e numa porta de controle (15060). O IP/porta locais reais vão em Via/Contact/SDP.
2. O servidor responde `200 OK` com a cópia exata do que recebeu em `X-Rx-B64` (base64, opaco para ALG) e o `ip:porta` de origem que viu em `X-Seen-From`.
3. O cliente compara **por cabeçalho/linha** o enviado × recebido (alteração na **ida**) e valida os campos da resposta (alteração na **volta**). Reescrita de endereço (Via, Contact, SDP `c=`/`o=`/`m=`) só na 5060 = ALG; NAT sozinho não conta.

Timeout **não** é evidência de ALG: vira "sem resposta" e o veredito só considera suspeito se o controle responde e a 5060 não.

## Build
```bash
go build -o bin/ ./cmd/...                                   # nativo
GOOS=windows GOARCH=amd64 go build -o bin/sipalg-detector.exe ./cmd/sipalg-detector
GOOS=linux   GOARCH=amd64 go build -o bin/sipalg-server       ./cmd/sipalg-server
```
Só stdlib. Testes: `go test -race ./...` (inclui integração em loopback com um "ALG falso").

## Servidor (em IP público)
```bash
sipalg-server -listen 0.0.0.0 -ports 5060,15060 [-advertise <IP público>] [-v]
```
- `-advertise` faz a resposta ao INVITE trazer Contact + SDP, permitindo checar reescrita também na volta.
- O servidor só responde a quem manda `User-Agent: SIP-ALG-Detector/...`, ignora datagramas > 2048 bytes e limita 20 pkt/s por IP (evita virar refletor UDP). Libere UDP 5060 e 15060 no firewall.

## Cliente
```bash
sipalg-detector [flags] <host>
  -port 5060  -control-port 15060  -local-port 0 (5060 testa origem 5060)
  -timeout 3s  -retries 1  -repeat 3  -json  -v
```

| Exit | Veredito |
|---|---|
| 0 | `CLEAN` – nenhum ALG detectado |
| 1 | `ALG_DETECTED` (só na SIP) ou `ALG_DETECTED_ALL_PORTS` |
| 2 | `SUSPECT` / `INCONCLUSIVE` |
| 3 | erro de uso/rede local |
