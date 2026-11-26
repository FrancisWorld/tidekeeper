# tidekeeper

[English](README.md) | [Português (Brasil)](README.pt-BR.md)

[![ci](https://github.com/FrancisWorld/tidekeeper/actions/workflows/ci.yml/badge.svg)](https://github.com/FrancisWorld/tidekeeper/actions/workflows/ci.yml)
[![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Operator Kubernetes que publica uma nova revisão deslocando os pesos de um `HTTPRoute` (Gateway API) em etapas analisadas, e promove ou faz rollback sozinho.

## Por que existe e o que é difícil

Entrega progressiva parece simples ("manda 5%, confere, manda 25%...") até o controlador enfrentar o mundo real:

- **A rota é estado compartilhado.** Pessoas, gateways e outros controladores editam o mesmo `HTTPRoute`. Toda escrita precisa ser condicionada à versão lida, repetida com dados frescos em caso de conflito e nunca pode sobrescrever a alteração de outro. Pesos alterados "por fora" são revertidos.
- **Uma queda entre "rota alterada" e "status salvo" não pode deixar status e rota discordando sobre qual backend está no ar.** O tidekeeper deriva o peso desejado do estado persistido e ordena as escritas: etapas escrevem a rota primeiro, desfechos terminais (promoção, rollback) escrevem o status primeiro, e uma nova revisão só começa depois que o desfecho anterior está confirmado na rota. Eventos saem depois que o status é gravado, então um reprocessamento não os duplica. Há testes com injeção de falhas, mas o comportamento é "pelo menos uma vez", não uma garantia transacional (veja Limitações).
- **Não conseguir medir não é o mesmo que estar saudável.** Resultado vazio, erro do provedor e timeout são resultados explícitos com política própria, em vez de contarem em silêncio como sucesso.
- **Limpeza.** Apagar um rollout no meio do caminho não deveria deixar o tráfego dividido; é para isso que existe o finalizer: ele restaura a rota para o backend estável e só é removido quando isso está confirmado, ou é impossível porque a rota ou a regra não existem mais.

A lógica de decisão fica numa máquina de estados pura, sem imports do Kubernetes (`internal/rollout`). Cada transição (pausas, portões de aprovação, substituição por uma revisão mais nova) é coberta por tabelas e por uma simulação aleatória, e o controlador é uma casca fina e reexecutável em volta dela.

## Arquitetura

```mermaid
flowchart LR
  user([kubectl / GitOps]) -->|ProgressiveRollout, MetricTemplate| api[(kube-apiserver)]
  api -->|admission| wh[webhook de validação]
  api <-->|watch + patch de status| ctrl
  subgraph manager do tidekeeper - com eleição de líder
    ctrl[reconciler] -->|Input| sm[[máquina de estados<br/>internal/rollout]]
    sm -->|Transition: peso, estado, eventos| ctrl
    ctrl -->|na hora?| an[executor de análise]
    an -->|instant query, em paralelo| prom[(API Prometheus)]
  end
  ctrl -->|"update condicional (resourceVersion)"| route[HTTPRoute]
  route --> gw[Implementação do Gateway]
  gw -->|90% / 10%| blue[Service blue] & green[Service green]
```

```mermaid
stateDiagram-v2
  [*] --> Progressing: nova revisão
  Progressing --> Progressing: tempo cumprido e análise passou, próxima etapa
  Progressing --> Paused: spec.paused ou portão de aprovação
  Paused --> Progressing: retomado ou aprovado
  Progressing --> Succeeded: última etapa concluída, papéis trocam
  Progressing --> RolledBack: N execuções seguidas falharam
  Succeeded --> Progressing: nova revisão
  RolledBack --> Progressing: nova revisão
```

Dois Services se alternam nos papéis. No início `spec.backends[0]` é o estável; depois de uma promoção os papéis se invertem (registrado em `status.stableService` / `status.canaryService`), então a próxima revisão sempre vai para o Service ocioso e o mesmo fluxo se repete. O tidekeeper só move tráfego; não cria workloads.

## O que vem no projeto

| Peça | Onde |
|---|---|
| CRDs `ProgressiveRollout` e `MetricTemplate` (v1alpha1, subrecurso status, colunas, regra CEL) | `api/v1alpha1`, gerados em `config/crd/bases` |
| Etapas com peso, tempo de espera, portões de aprovação, pausa manual | `internal/rollout` |
| Análise estilo Prometheus atrás de uma interface `Provider` injetável | `internal/analysis` |
| Reconciler: pesos da rota, reversão de drift, finalizer, conditions, eventos | `internal/controller` |
| Webhook de validação com imutabilidade durante o rollout | `internal/webhook`, `internal/validation` |
| Eleição de líder, probes, desligamento gracioso | `internal/operator`, `cmd/tidekeeper` |
| Métricas do operador e dashboard Grafana | `internal/metrics`, `charts/tidekeeper/dashboards` |
| RBAC de privilégio mínimo gerado dos markers do código | `config/rbac`, `clusterrole.yaml` do chart |
| Chart Helm (CA própria ou cert-manager para o webhook) | `charts/tidekeeper` |

## Início rápido

Nada abaixo precisa de cluster: os testes sobem um `kube-apiserver` e um `etcd` reais com o [envtest](https://book.kubebuilder.io/reference/envtest).

```sh
make tools      # setup-envtest e helm em ./bin (ignorado pelo git)
make envtest    # kube-apiserver/etcd/kubectl em ./testbin (ignorado pelo git)
make test       # suítes unitárias + envtest, com race detector
make lint       # golangci-lint
make helm       # helm lint + helm template em todos os modos de certificado
make build      # ./bin/tidekeeper
```

Para testar num cluster (eu não fiz; veja Limitações) é preciso ter os CRDs da Gateway API e uma implementação de Gateway:

```sh
make docker-build IMG=registry.example.test/tidekeeper:0.1.0   # publique onde o cluster consiga baixar
helm install tidekeeper charts/tidekeeper -n tidekeeper --create-namespace \
  --set image.repository=registry.example.test/tidekeeper --set image.tag=0.1.0
kubectl apply -f config/samples/checkout.yaml
kubectl get progressiverollouts -w
kubectl annotate progressiverollout checkout delivery.tidekeeper.dev/approved-step=1   # abre o portão da etapa 1
```

### Exemplo

```yaml
apiVersion: delivery.tidekeeper.dev/v1alpha1
kind: ProgressiveRollout
metadata:
  name: checkout
spec:
  revision: v2                      # altere para iniciar o próximo rollout
  route: {name: checkout, ruleName: main}
  backends:
    - {name: checkout-blue,  port: 8080}
    - {name: checkout-green, port: 8080}
  steps:
    - {weight: 5,  duration: 2m}
    - {weight: 25, duration: 5m, requireApproval: true}
    - {weight: 60, duration: 5m}
  analysis:
    interval: 30s
    failureLimit: 3
    metrics: [{templateRef: error-rate}]
```

Consultas de métricas só são permitidas para hosts em `manager.allowedProviderHosts` (padrão do chart: `*.monitoring.svc` e `*.monitoring.svc.cluster.local`), por isso o exemplo aponta para `prometheus-operated.monitoring.svc`; ajuste o valor ao seu Prometheus. Detalhes em Decisões de projeto.

O exemplo completo (rota e `MetricTemplate` com query PromQL parametrizada) está em `config/samples/checkout.yaml`; a suíte de integração o aplica pelo webhook real, então ele não envelhece sem ninguém notar.

### Saída real

Esta linha do tempo foi impressa por um teste descartável contra o envtest (apiserver real, CRDs, webhook e controlador do projeto; o provedor de métricas é um stub com script, ou seja, não há Prometheus no caminho). Etapas de 10% e 50% com 1 s de espera e análise a cada 100 ms, num notebook Apple Silicon com 8 GB. A revisão `v2` é saudável; a `v3` reporta taxa de erro 0,5 contra um limite de 0,1:

```text
+  0.1s phase=Progressing rev=v2 step=0 canary=green-demo/10% route[blue=90 green=10] holding step 1/2 at 10%, waiting for a passing analysis run
+  1.1s phase=Progressing rev=v2 step=1 canary=green-demo/50% route[blue=50 green=50] holding step 2/2 at 50%
+  2.1s phase=Succeeded   rev=v2 step=1 canary=blue-demo/0%   route[blue=0 green=100]  revision "v2" promoted to 100%
--- revision v3 is unhealthy (error rate 0.5, threshold 0.1) ---
+  2.1s phase=Progressing rev=v3 step=0 canary=blue-demo/10%  route[blue=10 green=90]  analysis failed (1/2): error-rate: 0.5 < 0.1 is false
+  2.3s phase=RolledBack  rev=v3 step=0 canary=blue-demo/0%   route[blue=0 green=100]  rolled back after 2 consecutive failed analysis runs: error-rate: 0.5 < 0.1 is false
events: Promoted RolledBack RolloutStarted RolloutStarted StepEntered StepEntered StepEntered
```

Repare na troca de papéis: depois de promover a `v2`, o `green` é o estável e o `blue` é o candidato da `v3`.

## Decisões de projeto e trade-offs

- **Máquina de estados pura, casca imperativa.** `rollout.Next(Input) Transition` não tem relógio, cliente nem aleatoriedade própria. O custo é uma camada de conversão entre status e estado; o ganho é que a conta de tempo após pausa, a ordem dos portões e a substituição de revisão são testáveis por tabela.
- **Reconcile por nível com escritas ordenadas.** O peso desejado é função do status persistido. Nas etapas comuns a rota é escrita primeiro e o status depois: se a escrita da rota falha, o status fica onde estava (e `RouteSynced=False`); se a do status falha, a mesma etapa é reprocessada. Em promoção ou rollback a ordem se inverte: o desfecho, com a troca de papéis, é gravado primeiro e a rota é alinhada depois (e reforçada a cada passada seguinte); enquanto isso `RouteSynced` fica `False`. Uma nova revisão primeiro reaplica o desfecho anterior na rota dele e não começa se isso falhar, então nunca parte de uma ideia errada de qual backend está no ar.
- **O rollout roda a partir de um snapshot do spec.** Quando uma revisão começa, rota, backends, etapas e análise são copiados para `status.plan`; o controlador lê só isso enquanto o rollout está em andamento. Editar esses campos na mesma revisão é recusado pelo webhook e, se o webhook estiver desligado ou com `failurePolicy: Ignore` deixar a edição passar, o controlador continua executando o plano original e reporta `SpecCurrent=False` com um evento de aviso. Mude `spec.revision` para aplicar um novo plano. Um índice de etapa fora do plano faz a máquina segurar e avisar; ela nunca conclui "terminou" e promove. Custo: um campo de status que duplica parte do spec, e não dá para ajustar etapas em andamento.
- **Lock otimista na rota, leitura fresca no conflito.** A escrita leva o `resourceVersion`; no conflito a rota é relida do API server (não do cache) e a edição recalculada. Só os `backendRef`s dos dois Services gerenciados são tocados, então mirrors e backends alheios sobrevivem. Custo: um GET sem cache por alteração.
- **Dois Services alternados em vez de clonar workloads.** Mantém o operador fora do gerenciamento de Deployments e do RBAC correspondente. Custo: seu pipeline precisa publicar no Service ocioso (`status.canaryService`).
- **Sem dados é falha por padrão.** `MetricTemplate.spec.noData: Fail` trata resultado vazio como não saudável; `Ignore` o torna inconclusivo e a etapa espera uma execução que passe em vez de avançar às cegas. Query que devolve várias séries é erro, não média.
- **Erro do provedor conta como execução falha**, amortecido por `failureLimit` (falhas consecutivas, padrão 3): um soluço do Prometheus não derruba a release, mas um backend de métricas morto derruba.
- **Proteção contra injeção e SSRF.** `spec.revision` precisa ser um valor seguro de label (pode aparecer no PromQL); templates só enxergam cinco variáveis conhecidas e erram em typos. Para onde um MetricTemplate pode apontar é **negado por padrão**: `--allowed-provider-hosts` recebe padrões glob sobre `host[:porta]` (por exemplo `*.monitoring.svc:9090`; entrada sem porta vale para qualquer porta), lista vazia não permite nada e a análise falha com um erro que cita a flag, e `*` é a adesão explícita a qualquer host. O chart usa por padrão `*.monitoring.svc` e `*.monitoring.svc.cluster.local` e pode gerar uma `NetworkPolicy` opcional que limita a saída do pod a DNS, API server e Prometheus. O cliente HTTP não segue redirects e limita o tamanho da resposta. É uma lista de permissão sobre o texto do host da URL: não resolve nomes, então combine com a NetworkPolicy se quiser que a rede também imponha.
- **Modos de falha do webhook.** `failurePolicy: Fail` (padrão) significa que nada inválido é admitido, mas rollouts não podem ser editados nem apagados enquanto o operador estiver fora. `Ignore`, ou `webhook.enabled=false`, mantém a API gravável mas perde as regras de admissão (validação semântica, congelamento do plano em andamento). O controlador não depende da admissão: revalida o spec a cada passada, roda a partir do snapshot do plano, e o schema do CRD (tipos, faixas, regra CEL de backends distintos) vale em todos os modos.
- **Aprovação é uma annotation comparada numericamente** (`approved-step >= índice da etapa`): nada a resetar e nenhuma corrida entre aprovar e o controlador.
- **Defaults no schema do CRD**, regras semânticas em `internal/validation`, usadas pelo webhook e pelo controlador (um objeto admitido com o webhook fora do ar é reportado como `InvalidSpec` em vez de executado).
- **TLS do webhook** gerado pelo chart (CA autoassinada, preservada entre upgrades consultando o Secret existente) ou emitido pelo cert-manager.

## Estratégia de testes

| Camada | O que prova | Onde |
|---|---|---|
| Tabelas da máquina de estados + 300 simulações aleatórias com seed | transições, crédito de tempo após pausa, portões, substituição, invariantes (peso nunca cai em andamento, termina, rollback deixa 0%) | `internal/rollout` |
| Cliente Prometheus contra `httptest` | vetor/escalar/NaN/vazio/várias séries, erros, limite de tamanho, cancelamento, redirects, lista de hosts negada por padrão e casamento de padrões | `internal/analysis` |
| Avaliador | paralelismo com timeout por métrica, políticas de `noData`, agregação | `internal/analysis` |
| Reconciler com fake client | promoção com troca de papéis, rollback, rota/template/regra ausentes, spec inválida, drift, pausa, aprovação, conflitos injetados (transitório e persistente), replay após falha de status, promoção gravada antes da troca da rota, nova revisão chegando antes de uma promoção pendente alcançar a rota, edições do spec e índice de etapa corrompido sem alterar o plano em andamento, finalizer ao apagar (inclusive rota tocada antes da primeira escrita de status), dois reconcilers disputando a mesma rota | `internal/controller` |
| envtest (apiserver + etcd reais, webhook real sobre TLS) | promoção e rollback de ponta a ponta, reversão de drift, escritor externo martelando a rota sem perder atualizações, portão de aprovação, criação pausada, finalizer, rota criada depois, defaults e CEL do CRD, rejeições e imutabilidade do webhook, edições que contornam a admissão (etapas encurtadas, rota trocada) sem alterar um rollout em andamento, exemplos aceitos, duas réplicas disputando o Lease com failover | `test/integration` |
| Chart renderizado com `helm` real | RBAC renderizado igual ao gerado, CRDs do chart iguais aos gerados, caminhos do webhook e CA conferem, certificado verifica para o DNS do Service, pod endurecido, padrões de hosts do provedor, NetworkPolicy, modo cert-manager, objetos opcionais | `test/chart` |

Medido na máquina descrita acima, `make test` (com race detector) passa; a cobertura de `internal/...` e `cmd/...` é de cerca de 91% num perfil mesclado que conta a suíte envtest (a função `main` e alguns ramos de erro da montagem do manager não são exercitados).

## Limitações

- **Nunca rodou num cluster de verdade nem contra uma implementação real de Gateway.** Os testes provam que o operador escreve os pesos corretos num apiserver real; como cada gateway os respeita está fora do que verifiquei.
- Apenas instant queries do Prometheus; uma série por query.
- Pesos em porcentagem inteira; sem roteamento por header/cookie, sem etapa de mirror, sem escalonamento automático dos workloads.
- Criar o objeto inicia imediatamente um rollout da sua `revision`.
- A ordem das escritas é "pelo menos uma vez", não transacional. Depois de uma promoção ou rollback há uma janela, até a próxima passada bem-sucedida, em que o status já registra o desfecho enquanto o HTTPRoute ainda está atrasado (`RouteSynced=False`). Eventos e contadores saem depois da escrita do status, então uma queda logo após ela pode perdê-los; uma nova tentativa após falha na escrita do status pode, raramente, repetir um evento.
- Apagar um rollout só restaura a rota se ela e a regra ainda existirem; se foram removidas não há o que restaurar e o finalizer é liberado. Um rollout cujo status nunca foi gravado só restaura a rota se ela der peso positivo ao segundo backend, para nunca modificar uma rota que ele não tocou.
- A annotation de aprovação não tem autorização separada: quem pode editar o objeto pode aprovar.
- O endpoint de métricas é HTTP puro em `:8080` (raspe dentro do cluster; a `NetworkPolicy` fica por sua conta).
- Os certificados do webhook gerados pelo chart valem 10 anos por padrão e não são rotacionados automaticamente; use cert-manager se precisar de rotação. O Helm não atualiza `crds/`; aplique-os manualmente ao atualizar.
- `v1alpha1`: sem webhook de conversão, mudanças incompatíveis são possíveis.
- O workflow de CI foi checado com `actionlint`, mas ainda não rodou no GitHub. A imagem foi construída com o builder legado do Docker porque o `buildx` não está instalado na minha máquina.

## Licença

[MIT](LICENSE)

---

Built by [Chico Oliveira](https://github.com/FrancisWorld)
