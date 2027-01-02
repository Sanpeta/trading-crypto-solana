<div align="center">

# ⚡ trading-crypto-solana

**Pipeline open source e orientado a eventos para trading de memecoins na Solana — em Rust 🦀 e Go 🐹.**

Detecta pools novos em tempo real → aplica checagens de risco on-chain → executa via Jupiter Ultra → gerencia a saída com TP / SL / trailing stop.

[![CI](https://github.com/Sanpeta/trading-crypto-solana/actions/workflows/ci.yml/badge.svg)](https://github.com/Sanpeta/trading-crypto-solana/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

[English](README.md) · [Português (BR)](README.pt-BR.md)

</div>

<p align="center"><img src="docs/assets/dashboard.png" alt="Live dashboard: open positions with PnL, risk decisions and trades" width="900"></p>

---

> [!WARNING]
> **Este software negocia dinheiro real na mainnet.** Memecoins são extremamente arriscadas, a maioria vai a zero
> e nenhuma checagem automática detecta todo rug pull. O projeto é disponibilizado para **fins educacionais e de pesquisa**,
> **sem garantia** (veja a [LICENSE](LICENSE)). **Não é recomendação de investimento.**
> Use sempre uma **carteira quente dedicada** contendo apenas o que você aceita perder.

---

## 💡 Por que este projeto?

A maioria dos bots de trading na Solana é fechada, cobra assinatura e guarda a sua chave — ou é um script
gigante impossível de auditar. Aqui a proposta é outra:

- **Serviços pequenos e com uma única responsabilidade** — cada um cabe em um arquivo que se lê em minutos.
- **Self-custody** — a chave privada nunca sai da sua máquina; só o executor tem acesso a ela.
- **Decisões transparentes** — todo aprovar/rejeitar é publicado com score, motivos e métricas.
- **Poliglota por design** — Rust onde latência e SDK Solana importam, Go onde simplicidade importa.
- **Plugável** — os serviços só conversam via canais Redis; dá para trocar ou adicionar um em qualquer linguagem.

## ✨ Funcionalidades

| | |
|---|---|
| 🔭 **Descoberta em tempo real** | `logsSubscribe` via WebSocket nas graduações da Pump.fun (PumpSwap) e nos pools novos da Raydium AMM V4; escolha com `SCANNER_SOURCES` |
| 🛡️ **Checagens on-chain** | Mint/freeze authority, extensões perigosas de Token-2022, concentração top-10, % da dev wallet, % de LP queimado |
| 💧 **Checagem de liquidez** | Cotação real no Jupiter Ultra para o *seu* tamanho de trade → rejeita price impact alto |
| 📝 **Decisões auditáveis** | Toda decisão (score + motivos + métricas) vai para `trade_decisions` |
| 🚀 **Execução via Jupiter Ultra** | `/order` → assinatura local → `/execute` (proteção MEV, slippage e priority fee automáticos) |
| 🧪 **Paper trading** | `DRY_RUN=true` (padrão nos templates): cotações reais, fills simulados, **nada é assinado** |
| 📈 **Gestão de posição** | Take profit, stop loss, trailing stop e tempo máximo, marcados a mercado a cada N segundos |
| 📊 **Dashboard ao vivo** | Interface web só-leitura em `localhost:8080`: posições com PnL ao vivo, decisões de risco e trades via SSE |
| ♻️ **Estado resistente a crash** | Posições persistidas no Redis (`positions`, `pos:<mint>`) e recarregadas no restart |
| 🐳 **Sobe com um comando** | `docker compose up` — Redis com healthcheck + 4 serviços |

## 🏗 Arquitetura

```mermaid
flowchart LR
    RPC[(Solana RPC<br/>HTTP + WSS)]
    JUP[(Jupiter<br/>Ultra API)]
    S["🔭 solana-scanner<br/><sub>Rust</sub>"]
    R["🛡️ risk-guard<br/><sub>Rust</sub>"]
    E["🚀 solana-executor<br/><sub>Go</sub>"]
    P["📈 position-manager<br/><sub>Go</sub>"]

    RPC -- logsSubscribe --> S
    S -- trade_signal_raw --> R
    R -- "trade_signal (BUY)" --> E
    R -. trade_reject / trade_decisions .-> X[["👀 dashboards / alertas"]]
    E -- trade_fills --> P
    P -- "trade_signal (SELL)" --> E
    R <-- cotações --> JUP
    E <-- "order / execute" --> JUP
    P <-- cotações --> JUP
```

Os serviços conversam por **Redis Streams** com consumer groups: mensagem publicada com um serviço fora do ar
(ou que caiu no meio do processamento) é entregue quando ele volta. Tudo também é espelhado em Pub/Sub, então
`redis-cli SUBSCRIBE` continua funcionando. O executor ignora sinais com mais de `MAX_SIGNAL_AGE_SECONDS` (30s).

**Ciclo de vida de um trade**

1. O `solana-scanner` vê uma graduação da Pump.fun ou um pool novo da Raydium V4 → busca a transação → publica o mint novo em `trade_signal_raw`.
2. O `risk-guard` lê a conta do mint, holders, LP e uma cotação Jupiter → calcula o score → publica **PASS** em `trade_signal` ou **REJECT** em `trade_reject` (e sempre em `trade_decisions`).
3. O `solana-executor` recebe o BUY → pede a ordem ao Ultra → assina localmente → executa → espera a confirmação on-chain → publica o **fill** em `trade_fills`.
4. O `position-manager` abre a posição → recota a cada `CHECK_INTERVAL_SECONDS` → quando uma regra de saída dispara, publica **SELL** em `trade_signal`.
5. O executor vende → publica o fill de SELL → a posição é encerrada e removida do Redis.

| Serviço | Linguagem | Consome | Produz | Usa chave privada? |
|---|---|---|---|---|
| `solana-scanner` | Rust | logs WSS | `trade_signal_raw` | ❌ |
| `risk-guard` | Rust | `trade_signal_raw` | `trade_signal`, `trade_reject`, `trade_decisions` | ❌ |
| `solana-executor` | Go | `trade_signal` | `trade_fills`, `trade_errors` | ✅ **só ele** |
| `position-manager` | Go | `trade_fills` | `trade_signal` (SELL) | ❌ |
| `dashboard` | Go | `trade_decisions`, `trade_fills`, `trade_errors`, `pos:*` | web em `127.0.0.1:8080` | ❌ |
| `recorder` | Go | todos os streams, `pos:*` | Postgres | ❌ |
| `notifier` | Go | `trade_decisions`, `trade_fills`, `trade_errors`, `pos:*` | Telegram, `trade_signal` (seus toques) | ❌ |

Os formatos JSON de cada canal estão em [Message contracts](README.md#-message-contracts-redis) e, como JSON Schema, em [`schemas/`](schemas).

## 🛡 Motor de risco

A análise leva cerca de um segundo por token. Cada mint começa com score `0`. É **aprovado** quando **não há falha grave** e **score ≥ 0**.

| Checagem | Passa | Falha | Falha grave? |
|---|---:|---:|:---:|
| Owner do mint é SPL Token / Token-2022 | — | −50 (para) | ✅ |
| Token-2022 permitido por `ALLOW_TOKEN_2022` ² | +2 | −40 | ✅ |
| `mintAuthority` revogada | +10 | −80 | ✅ |
| `freezeAuthority` revogada | +8 | −60 | ✅ |
| Supply > 0 | — | −30 | |
| Top-10 holders ≤ `MAX_TOP10_PCT` ¹ | +10 | −50 | ✅ |
| Criador tem ≤ `MAX_DEV_WALLET_PCT` do supply ³ | +3 | −25 | ✅ |
| Criador lançou ≤ `MAX_CREATOR_TOKENS_24H` tokens em 24h ³ | — | −25 | ✅ |
| Jupiter cota a compra e a venda | — | −10 | ✅ |
| Comprar e vender na hora perde ≤ `MAX_ROUND_TRIP_LOSS` ⁴ | +5 | −50 | ✅ |
| Price impact Ultra ≤ `MAX_PRICE_IMPACT` | +8 | −35 | ✅ |
| SOL no pool de lançamento ≥ `MIN_LIQUIDITY_SOL` | +5 | −40 | ✅ |
| LP queimado ≥ `MIN_LP_LOCKED_PCT` | +10 | −5 (ou −40 com `REQUIRE_LP_LOCKED`) | se exigido |

¹ Contas que guardam liquidez, e não pessoas, ficam **fora** do top-10: a authority da Raydium AMM V4 (cofres do
pool), o pool de graduação do token na Pump.fun e o incinerator, além dos owners em `EXCLUDED_HOLDER_OWNERS`. A fatia
delas aparece em `metrics.pool_pct`. Outros pools PumpSwap **contam** como concentração: o criador pode abrir um,
guardar metade do supply lá e sacar depois.

² Todo token atual da Pump.fun é Token-2022, então `false` rejeita todos. `safe` aceita só quando todas as extensões
são descritivas (metadados, grupos); o resto é rejeitado, inclusive tipos desconhecidos.

³ Só para tokens da Pump.fun: o criador fica gravado no pool de graduação. Quem conta os lançamentos é o seu próprio
bot, então a contagem começa quando ele começa. Em 180 graduações ao longo de 8,6 horas (janeiro de 2027), 28 dos 33
tokens de criadores com mais de um lançamento terminaram com menos de 2 SOL de liquidez, contra 78 dos outros 147.

⁴ Os tokens da cotação de compra são cotados de volta como venda. Pools saudáveis perdem de 1 a 3% com taxas e impacto;
os esvaziados perderam de 15 a 99%. Um token que a Jupiter não consegue vender também é rejeitado. Uma cotação não é uma
venda real, então isso não pega um token que bloqueia só algumas carteiras.

Um token que não pôde ser lido depois de várias tentativas é rejeitado com `analysis_failed`: todo token tem decisão.

### Está dando dinheiro?

O `make report` (ou `make report DAYS=30`) começa pelo resultado das operações, com simuladas e reais separadas, no
total e por perfil, motivo de saída e fonte: quanto rendeu, quantas ganharam, média, mediana, melhor e pior, a maior queda do
acumulado e o tempo médio de cada posição.

Posições ainda abertas, ou vendidas só em parte, aparecem na contagem mas não têm resultado. As cotações já incluem
taxas de swap e impacto no preço; os custos de rede são descontados à parte (0,00002 SOL por posição). A simulação
executa no preço cotado, e uma operação real pode sair pior quando o preço se move rápido: **espere resultados reais
abaixo dos simulados.**

### O filtro está acertando?

O `recorder` grava tudo no Postgres e continua acompanhando cada token analisado, **inclusive os rejeitados**: salva o
preço 1m, 5m, 15m, 1h, 6h e 24h depois da decisão. A segunda metade do `make report` mostra:

- o que aconteceu com os tokens aprovados, ao lado dos rejeitados;
- para os barrados por um **único** filtro, o que aquele filtro deixou de fora. Se a maioria subiu, ele está rígido demais.

Consulte antes de mudar um limite. Linhas com menos de 30 tokens vêm marcadas, porque dizem mais sobre sorte. Para
consultar os dados direto: `make psql`.

## 📉 Estratégia de saída

| Regra | Variável | Padrão | Dispara quando |
|---|---|---|---|
| ⏳ Tempo máximo | `MAX_HOLD_SECONDS` | `600` | idade da posição ≥ limite |
| 🛑 Stop loss | `STOP_LOSS_PCT` | `0.10` | PnL ≤ −10% |
| ⚖️ Stop no zero a zero | `BREAKEVEN_AFTER_PCT` | desligado | o pico chegou nesse nível **e** o PnL voltou a zero; a partir daí substitui o stop loss |
| ✅ Take profit | `TAKE_PROFIT_PCT` | `0.20` | PnL ≥ +20%, vende tudo |
| 🪜 Take profit em degraus | `TAKE_PROFIT_LADDER` | desligado | vende em partes; substitui o take profit |
| 📉 Trailing stop | `TRAIL_ACTIVATE_PCT` / `TRAIL_DROP_PCT` | `0.10` / `0.06` | pico ≥ +10% **e** queda ≥ 6 p.p. do pico |

Com `TAKE_PROFIT_LADDER=0.30:0.50,0.80:0.25`, metade é vendida em +30% e mais um quarto em +80%. O último quarto fica até
outra regra vender. As partes são do total comprado.

Uma venda que falha é reenviada depois de 2, 4, 8… segundos, até `SELL_RETRY_SECONDS`. Cada decisão de venda tem um id,
e o executor nunca executa a mesma duas vezes.

## 🎛 Perfis

Um perfil decide como o bot inteiro opera: o que compra, quanto arrisca e quando vende.

```bash
make profile                  # quais existem e qual está em uso
make profile NAME=moderate    # escolhe
make up-dry                   # aplica
```

| | `conservative` | `moderate` | `aggressive` |
|---|---|---|---|
| Cada compra | 0,01 SOL | 0,02 SOL | 0,05 SOL |
| O pool precisa ter | 50 SOL | 20 SOL | 10 SOL |
| Top 10 holders / criador, no máximo | 25% / 1% | 35% / 3% | 50% / 5% |
| Abertas ao mesmo tempo | 2 | 3 | 5 |
| Para de comprar depois de perder, em 24h | 0,02 SOL | 0,05 SOL | 0,1 SOL |
| Stop loss | −8% | −12% | −25% |
| Realiza lucro em | +15%, +30% | +25%, +60%, o resto segue | +50%, +150%, o resto segue |
| Segura por, no máximo | 5 min | 15 min | 1 h |

**São pontos de partida, não estratégias comprovadas.** Rode um em simulação por um tempo e veja o `make report`, que
separa o resultado por perfil.

**O seu:** copie um para `profiles/mine.conf`, mude e rode `make profile NAME=mine`. O git ignora esse arquivo. O que você
deixar de fora vem dos `.env`. `make profile NAME=none` volta a usar só os `.env`.

- O que já está aberto mantém as regras de saída com que foi comprado.
- **Um perfil de outra pessoa não consegue tirar o seu dinheiro.** Ele só pode mudar os 20 ajustes listados em
  [`scripts/env.sh`](scripts/env.sh), nunca chaves, carteiras, endereços ou `DRY_RUN`. Os serviços se recusam a iniciar com
  um que tente. Ainda pode ser uma estratégia ruim.
- Os limites do `solana-executor/.env` são o teto: um perfil pode apertar, nunca afrouxar.

## 💬 Telegram

1. Fale com o [@BotFather](https://t.me/BotFather), mande `/newbot` e coloque o token em `notifier/.env`, em `TELEGRAM_BOT_TOKEN`.
2. Rode `docker compose up -d notifier` e mande `/start` para o seu bot. Ele responde com o seu chat id.
3. Coloque o id em `TELEGRAM_CHAT_ID` e rode `docker compose up -d notifier` de novo.

| Comando | O que faz |
|---|---|
| `/status` | Simulação ou real, pausado ou não, posições abertas, quando o último token foi analisado |
| `/positions` | Cada posição aberta com o resultado, e botões para vender metade ou tudo |
| `/pnl` | Resultado das operações fechadas nas últimas 24 horas |
| `/pause` · `/resume` | Para de comprar, volta a comprar. As posições seguem sendo cuidadas |

**Para você decidir:** com `AUTO_BUY=false` em `risk-guard/.env`, os tokens aprovados são só anunciados, com um botão
**Buy**, em vez de comprados. O botão vale por 5 minutos.

Só os ids em `TELEGRAM_ALLOWED_USERS` podem dar ordens (só você, num chat privado). Com dinheiro real, toda ordem pede um
segundo toque, e os limites da conta continuam valendo. O que foi enviado com o bot desligado é ignorado quando ele
volta, menos o `/pause`. O bot nunca vê a chave da carteira.

## 🚀 Como rodar

**Pré-requisitos:** Docker + Compose v2, um RPC Solana com WebSocket (Helius, Triton, QuickNode…),
uma [API key da Jupiter](https://portal.jup.ag). A carteira **nova e dedicada** só é necessária para operar de verdade:
o executor começa em `DRY_RUN=true`.

```bash
git clone https://github.com/Sanpeta/trading-crypto-solana.git
cd trading-crypto-solana

# cria os .env, pergunta a URL do RPC e a chave da Jupiter uma vez e coloca onde precisa
make setup
# testa as chaves, o RPC e as configurações, e diz o que corrigir
make doctor

# imagens prontas (amd64/arm64) do GHCR: não compila nada. Roda em simulação
make pull up-dry
make logs
```

Os `.env` são ignorados pelo git: nunca commite. O `make setup` nunca muda um valor já preenchido, então pode rodar de
novo depois de atualizar. Para compilar do código: `docker compose up -d --build`. O `make up` segue o `DRY_RUN` do
`solana-executor/.env`, e `make` lista todos os comandos.

Acompanhe pelo dashboard em **http://localhost:8080** (para ver sem mainnet:
`docker compose up -d redis dashboard && scripts/demo-events.sh --seed-positions`). Ou direto no Redis:

```bash
scripts/redis-cli.sh SUBSCRIBE trade_decisions   # decisões de risco
scripts/redis-cli.sh SUBSCRIBE trade_fills trade_errors  # trades executados / falhos
scripts/redis-cli.sh SMEMBERS positions          # posições abertas
```

### 🧪 Paper trading (DRY_RUN)

Com `DRY_RUN=true` no `solana-executor/.env` (o padrão do template), o pipeline inteiro roda de verdade
(scanner, checagens, cotações Jupiter, TP/SL/trailing), mas o executor **nunca assina nem envia transação**:
a cotação vira um fill simulado com `"dryRun": true`, e o position-manager acompanha a posição com PnL ao vivo e prefixo `[DRY]`.
Não precisa de chave privada, carteira nem RPC no executor.

```bash
scripts/redis-cli.sh XADD trade_signal_raw '*' data '{"mint":"<QUALQUER_MINT>"}'            # checagem de risco
scripts/redis-cli.sh XADD trade_signal '*' data '{"action":"BUY","mint":"<QUALQUER_MINT>"}' # compra simulada
```

**Para operar de verdade:** crie uma carteira quente dedicada, coloque a chave no `solana-executor/.env`,
mude para `DRY_RUN=false` e reinicie o executor.

> [!CAUTION]
> Com `DRY_RUN=false`, toda mensagem em `trade_signal` **cria uma ordem real**.

## ⚙️ Configuração

Todas as variáveis estão documentadas e comentadas nos templates de cada serviço:
[`solana-scanner/.env.example`](solana-scanner/.env.example) ·
[`risk-guard/.env.example`](risk-guard/.env.example) ·
[`solana-executor/.env.example`](solana-executor/.env.example) ·
[`position-manager/.env.example`](position-manager/.env.example).
As tabelas completas (obrigatório / padrão) estão no [README em inglês](README.md#-configuration-reference).

## 🔐 Segurança

- **Só o `solana-executor` vê a chave privada.** Os outros usam apenas chaves públicas.
- Arquivos `.env` são ignorados pelo git e pelo Docker — as chaves entram em runtime, nunca na imagem.
- O CI roda [gitleaks](https://github.com/gitleaks/gitleaks) em todo push e PR; instale o hook de pre-commit do [CONTRIBUTING.md](CONTRIBUTING.md).
- O Redis é o plano de controle: **quem publica em `trade_signal` opera a sua carteira.** Nunca exponha a porta 6379. Definir `REDIS_PASSWORD` no `.env` da raiz passa a senha para todos os serviços.
- URLs de RPC costumam carregar a API key na query string — não cole em issues nem logs.

Vulnerabilidades: veja [SECURITY.md](SECURITY.md).

### Limites da conta

O executor guarda a chave, então a última palavra sobre cada compra é dele. **Vendas nunca são limitadas.** Os limites
já vêm ligados e sobrevivem a restarts; `0` desliga cada um.

- **Botão de parada:** `make pause` para de comprar na hora, `make resume` libera. O dashboard mostra `PAUSED`.
- **`MAX_OPEN_POSITIONS`** (5): a compra reserva a vaga antes da ordem, então uma rajada de sinais não passa do limite.
- **`MAX_DAILY_SPEND_SOL`** (1): total gasto em compras nas últimas 24h.
- **`MAX_DAILY_LOSS_SOL`** (0.1): resultado líquido das últimas 24h. Posições abertas contam pelo preço atual, ou como
  zero quando não dá para cotar.

Se não der para ler os limites, nada é comprado. Taxas de rede e aluguel de conta (cerca de 0,0008 SOL por token, devolvido depois da venda)
não entram na conta. Rode um único executor por carteira.

## 🚧 Limitações conhecidas

- Fontes cobertas: graduações da Pump.fun (30 a 50 por hora) e Raydium AMM V4 (cerca de uma por dia), medidas em
  dezembro de 2026. Raydium CPMM/LaunchLab, Meteora e tokens ainda na curva da Pump.fun não estão cobertos.
- A liquidez é checada na aprovação, não depois. A maioria dos tokens graduados perde quase toda ela em poucas horas
  (35 de 44 amostrados), então as posições ficam expostas a um esvaziamento repentino.
- Se o executor for morto entre o `/execute` e a confirmação on-chain, o fill daquele trade não é registrado e os tokens
  ficam sem stop loss. O mesmo acontece se o `/execute` nunca responder num trade *gasless* (a Jupiter paga a taxa, então
  não se sabe qual assinatura procurar). O valor ainda conta no gasto diário.
- A cobertura de testes é parcial: falta o score de risco como um todo (#27).

## 🗺 Roadmap

Próximos passos: mais fontes de lançamento (curva da Pump.fun, Raydium CPMM, Meteora), um backtester para comparar perfis
nos mesmos tokens, relatório Token Intel completo, web app e SDKs para plugins de estratégia.

**→ Plano completo no [ROADMAP.md](ROADMAP.md)**, acompanhado pelos [milestones](https://github.com/Sanpeta/trading-crypto-solana/milestones).

## 🤝 Contribuindo

Contribuições são muito bem-vindas — scanners, checagens de risco, estratégias de saída, testes, docs e traduções.
Leia o [CONTRIBUTING.md](CONTRIBUTING.md) e **nunca inclua chaves reais** num PR.
Se o projeto te ajudou, deixe uma ⭐!

## 📄 Licença

[MIT](LICENSE) © Sidnei de Souza Junior — sem afiliação com Solana Foundation, Jupiter, Raydium ou Helius.
