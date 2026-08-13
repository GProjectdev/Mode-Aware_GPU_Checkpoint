# Mode-Aware GPU Checkpoint

**English: [README.md](README.md)**

GPU 워크로드를 **두 가지 방식 중 하나로** 체크포인트하는 Kubernetes 오퍼레이터입니다.
시스템 레벨(GCR 인터셉터 + CRIUgpu)과 애플리케이션 레벨(FluidCR) 중 무엇을 쓸지는
**필드 하나**로 정합니다. 리소스 종류를 나누지 않습니다.

> **현재 상태: 빌드는 통과. 클러스터에서 돌려본 적은 없습니다.**
> `go vet`과 `go build`가 깨끗하게 통과합니다. 다만 이미지 빌드도, 배포도,
> 실제 체크포인트도 아직입니다. [구현 현황](#구현-현황) 참고.

---

## 왜 시스템을 둘로 나누지 않는가

두 경로는 앞은 다르지만 **뒤에서 합류합니다.**

```
[system]        인터셉터 freeze  ->  data.blob        ┐
                                                       ├─>  kubelet Checkpoint API  ->  tar
[application]   fluidcr-ctrl -> state_dict -> lock    ┘     POST https://<node>:10250
                                                             /checkpoint/<ns>/<pod>/<container>
```

이 호출 이후 — 스냅샷 회수, 저장소 업로드, status 기록 — 는 완전히 동일합니다.
시스템을 둘로 나누면 이 공통 배관이 두 벌 생깁니다.

설계를 결정한 세 가지입니다.

| | |
|---|---|
| **mode는 필드이지 kind가 아니다** | `AppCheckpoint` 종류를 따로 두면 `GPUCheckpoint`와 딱 한 필드(`fluidcrEndpoint`)만 다릅니다. 그마저도 `<podIP>:8298`로 유도되는 값입니다. 필드 하나 때문에 CRD·컨트롤러·RBAC·webhook이 두 벌이 될 이유가 없습니다. |
| **에이전트 하나, quiescer 둘** | 두 경로 모두 `nodes/checkpoint` create 권한이 필요합니다. 이 판에서 가장 강한 권한입니다. 나눠봐야 같은 노드 권한을 두 번 발급할 뿐 실질적인 격리가 없습니다. |
| **모드 배타성을 강제할 지점이 생긴다** | 컨트롤러가 둘이면 같은 Pod에 두 모드가 동시에 발동하는 걸 막는 코드가 어디에도 없습니다. 에이전트가 하나면 `Prepare` 직전에 한 번 검사하면 됩니다. |

![체크포인트 아키텍처](docs/architecture-checkpoint.png)

---

## Custom Resource

두 종류입니다. `mode`가 quiescer를 고르고, 나머지는 공유합니다.

### WorkloadCheckpoint — 사용자가 작성하는 것

```yaml
apiVersion: gpu-cr.io/v1alpha1
kind: WorkloadCheckpoint
metadata:
  name: train-system
spec:
  workloadRef: {kind: Deployment, name: cuda-train}
  container: cuda-app
  mode: system                    # system | application
  storageRef:
    type: nfs                     # local | nfs | s3 | http
    endpoint: "10.178.0.14"       # 외부 서버가 없으면 "none"
    path: /mnt/nfs/gcr
  schedule: "0 */6 * * *"         # "" 이면 즉시 1회
```

### GPUCheckpoint — 컨트롤러가 만드는 것

Pod마다 하나씩 생깁니다. `mode` · `storageRef` · `schedule`은 **상위 CR에서 찍어
내린 값**입니다. 노드 에이전트가 이 객체 하나만 보고 동작하게 하려는 것이고,
교차 조회가 없으면 RBAC도 reconcile 로직도 단순해집니다.

status가 복원 측으로 넘기는 정보 전부를 담습니다.

```yaml
status:
  mode: system
  checkpointURI: "nfs://10.178.0.14/mnt/nfs/gcr/cuda-train-7c9d8-abc-1786340472.tar"
  sourcePodUID:  "c8a67622-b7bf-4ee4-a236-26a909f79aa9"
```

세 개입니다. 일부러 넣지 않은 것이 둘 있습니다.

- **`data.blob` 위치** — tar와 같은 이름에 확장자만 `.blob`입니다. 저장하지 않고 유도합니다.
- **저장소 정보 재기술** — `checkpointURI`가 이미 스킴·호스트·경로를 다 담고 있습니다.

`storageRef` 세 필드가 URI로 합성됩니다.

```
nfs   + 10.178.0.14 + /mnt/nfs/gcr           ->  nfs://10.178.0.14/mnt/nfs/gcr/<pod>-<ts>.tar
local + none        + /var/lib/gcr-checkpoint ->  hostpath:///var/lib/gcr-checkpoint/<pod>-<ts>.tar
```

> `type: local`은 체크포인트가 만들어진 노드에만 남습니다. 다른 노드에서 복원할
> 계획이면 `nfs` · `s3` · `http`를 써야 합니다.

---

## 각 모드가 실제로 하는 일

### system — GCR 인터셉터 + CRIUgpu

GPU 상태를 **의도적으로 둘로 쪼갭니다.**

| 무엇 | 누가 | 어디에 |
|---|---|---|
| GPU 데이터 버퍼 (큰 쪽) | 인터셉터가 host로 복사 후 `munmap` | `data.blob` |
| GPU 제어상태 + CPU 프로세스 | CRIU + NVIDIA `cuda_plugin` | `.tar` |

버퍼를 미리 빼는 이유는 tar에 들어가면 CRIU 덤프 크기와 시간이 폭증하기 때문입니다.
대가는 **완전한 체크포인트가 tar + blob 둘**이라는 것입니다. tar만으로는 복원이
불가능합니다.

순서: 인터셉터에 freeze 신호 → `data.blob` 대기 → kubelet Checkpoint API 호출 →
remap 신호로 원본 Pod 재개.

### application — FluidCR

FluidCR은 PEP-451 import hook으로 PyTorch를 패치합니다. `SIGUSR1`을 받으면 워커가
`state_dict`를 저장하고 exit 99로 빠지며, launcher가 그것을 버퍼링한 뒤
`/checkpoint/<PID>/lock`을 만듭니다.

순서: `POST <podIP>:8298/checkpoint` → lock 파일 대기 → kubelet Checkpoint API 호출.
덤프 시점에는 GPU가 이미 teardown된 상태라 blob이 없고, 체크포인트 크기가 시스템
모드 대비 약 63% 작습니다.

---

## 사전 조건

체크포인트 계층은 이미 검증된 런타임 위에 올라갑니다. 아래부터 맞춰두세요.

| | 요구사항 | 확인 |
|---|---|---|
| 런타임 | GPU 복원 패치가 병합된 CRI-O | `crio --version` |
| CRIU | 4.2.x + `cuda_plugin.so` | `ls /usr/lib/criu/cuda_plugin.so` |
| crun | 같은 libcriu로 빌드 | `crun --version \| grep CRIU` |
| 드라이버 | NVIDIA 570 이상 | `nvidia-smi --query-gpu=driver_version --format=csv` |
| kubelet | `ContainerCheckpoint` feature gate | `kubectl get --raw /api/v1/nodes/<node>/proxy/configz \| grep -i checkpoint` |
| device plugin | NVIDIA device plugin 배포됨 | `kubectl -n kube-system get ds \| grep nvidia` |
| application 모드 | 이미지 안에 FluidCR | Pod에서 `pip show fluidcr` |

### 시작 전에 알아야 할 함정 하나

살아 있는 TCP 연결을 가진 워크로드를 체크포인트할 생각이라면
`/etc/criu/default.conf`에 **`tcp-close`가 있으면 안 됩니다.** 덤프 시점에 연결을
끊어버려 복원이 깨집니다. 일부 셋업 스크립트가 이걸 다시 써넣으므로, 노드를
새로 만든 뒤에는 파일을 확인하세요.

---

## 설치

```bash
kubectl apply -f config/namespace.yaml
kubectl apply -f config/crd/
kubectl apply -f config/rbac/

kubectl get crd | grep gpu-cr.io
# gpucheckpoints.gpu-cr.io        2026-08-12T…
# workloadcheckpoints.gpu-cr.io   2026-08-12T…
```

컨트롤러 Deployment와 에이전트 DaemonSet은 아직 공개 전입니다.
[구현 현황](#구현-현황)을 참고하세요.

---

## 실습

### system 모드

```bash
kubectl apply -f config/samples/workloadcheckpoint-system.yaml

kubectl get wckpt train-system
# NAME           MODE     WORKLOAD     PHASE     SCHEDULE      AGE
# train-system   system   cuda-train   Running   0 */6 * * *   5s

# Pod마다 하나씩 생긴 하위 CR
kubectl get gckpt -l gpu-cr.io/workload-checkpoint=train-system
```

`Completed`가 되면 복원 측에 넘길 세 값을 읽습니다.

```bash
kubectl get gckpt <name> -o jsonpath='{.status.mode}{"\n"}{.status.checkpointURI}{"\n"}{.status.sourcePodUID}{"\n"}'
```

**두 산출물이 모두 있는지** 확인합니다. 여기를 건너뛰는 경우가 많습니다.

```bash
ls -la /mnt/nfs/gcr/cuda-train-7c9d8-abc-1786340472.tar
ls -la /mnt/nfs/gcr/cuda-train-7c9d8-abc-1786340472.blob
```

원본 Pod이 죽지 않고 재개됐는지도 확인합니다.

```bash
kubectl logs cuda-train-7c9d8-abc | grep -E 'freeze:|remap:'
# [gcr][engine] remap: external blob -> VA + H2D; 0 failed
```

### application 모드

```bash
kubectl apply -f config/samples/workloadcheckpoint-application.yaml
```

중요한 신호는 하나 — 스냅샷 전에 lock 파일이 생겼는가입니다.

```bash
kubectl exec <pod> -- ls -la /checkpoint/*/
# latest.pt   lock          <- 둘 다 있으면 스냅샷해도 안전
```

복원하면 step 0이 아니라 체크포인트한 step부터 이어져야 합니다. 이것이
애플리케이션 모드에서 "체크섬 일치"에 해당하는 증거입니다.

---

## 체크포인트가 진짜 맞는지 확인하는 법

"명령이 0을 반환했다"는 검증이 아닙니다. 확인해야 할 것은 두 가지입니다.

**system 모드 — 텐서가 살아남았는가.** 체크포인트 전과 복원 후에 GPU 버퍼를 해싱해
digest가 같아야 합니다. 다르면 복원이 아니라 재할당이 일어난 것입니다.

**application 모드 — 학습이 이어졌는가.** 복원 후 처음 찍히는 step이 체크포인트
시점 근처여야 합니다. `epoch 0 step 0`이면 상태가 버려지고 컨테이너만 다시 뜬 것입니다.

---

## 문제 해결

| 증상 | 원인 | 조치 |
|---|---|---|
| `Error: No mapping for /var/lib/gcr-data mountpoint` | CRIU는 external bind mount마다 `ext-mount-map` 선언을 요구. GCR의 hostPath가 external | 병합된 CRI-O가 이 줄을 생성함 — 패치된 런타임인지 확인 |
| 복원이 시작조차 안 되고 CRIU 로그도 없음 | crun과 libcriu 버전 불일치로 CRIU config가 전달되지 않음 | 설치된 libcriu에 맞춰 crun 재빌드 |
| 복원은 됐는데 GPU 메모리가 이전 값 | blob remap 단계가 건너뛰어짐 | Pod 로그의 `remap:` 확인, `data.blob` staging 여부 확인 |
| 복원된 컨테이너에 `/dev/nvidia*` 없음 | 런타임이 CDI를 전제하고 NVIDIA 디바이스를 무조건 skip | 조건부 CDI 가드가 있는 패치 런타임 필요 |
| 체크포인트가 `-52 "Connected TCP socket"`로 실패 | `tcp-close`가 없는 상태에서 ESTABLISHED 연결 중 덤프 | 의도된 트레이드오프. 유휴 시점에 체크포인트하거나 `tcp-close`를 감수 |
| system 모드인데 `data.blob`이 없음 | 인터셉터가 freeze 신호를 못 받음 | `LD_PRELOAD`와 `/var/lib/gpu-cr/run` 마운트 확인 |

---

## 구현 현황

> `make build` 통과했습니다 (`go vet` 무경고, 바이너리 두 개 생성). **아직 안 한
> 것**: 이미지 빌드, 배포, 실제 체크포인트 실행. 아래 "런타임 미검증"은 컴파일은
> 되지만 한 번도 실행된 적 없는 코드라는 뜻입니다.

| 구성요소 | 상태 |
|---|---|
| CRD 정의 (`config/crd/`) | ✅ 작성 완료 |
| RBAC (`config/rbac/`) | ✅ 작성 완료 |
| 샘플 매니페스트 (`config/samples/`) | ✅ 작성 완료, CRD 스키마 검증 통과 |
| API 타입 + deepcopy (`api/v1alpha1/`) | ✅ 컴파일 통과 |
| WorkloadCheckpoint 컨트롤러 | ✅ 컴파일 통과, ⬜ 런타임 미검증 |
| 노드 에이전트 + `Quiescer` 인터페이스 | ✅ 컴파일 통과, ⬜ 런타임 미검증 |
| `gcrQuiescer` | ✅ 컴파일 통과, ⬜ 런타임 미검증 |
| `fluidcrQuiescer` | ✅ 컴파일 통과, ⬜ 런타임 미검증 |
| kubelet · FluidCR 제어 API 클라이언트 | ✅ FluidCR에서 이식 ([NOTICE](NOTICE)) |
| Deployment / DaemonSet 매니페스트 | ✅ 작성 완료 |
| 컨테이너 이미지 | ⬜ 빌드·배포 안 함 |
| 클러스터 end-to-end 실행 | ⬜ 한 번도 실행 안 함 |
| 병합 CRI-O 런타임 (의존성) | ✅ 구현·실측 완료, 별도 리포지토리 |

### 알려진 미비점

- `storageRef.type`의 `s3` · `http`는 조용히 체크포인트를 버리는 대신 "미구현"
  오류를 냅니다. `local`과 `nfs`는 파일시스템 복사로 동작하며, 에이전트가 저장소
  루트를 마운트하는 이유가 이것입니다.
- `schedule`은 `""`(1회)와 `"@every 6h"`만 지원합니다. cron 문법은 파서 의존성이
  필요해 아직 넣지 않았습니다.
- 모드 배타성은 아직 강제되지 않습니다 — 두 annotation 계열을 함께 단 Pod을
  거부하는 코드가 없습니다.

### 빌드

```bash
make build        # 검증됨: go vet 무경고, 바이너리 두 개 생성
make test
make docker-build REGISTRY=<레지스트리> TAG=<태그>
make deploy
```

### 구현 순서

1. `Quiescer` 인터페이스 + `gcrQuiescer` — 기존 GCR 노드 에이전트 로직 이식
2. 공통 트렁크 — kubelet Checkpoint API, 산출물 회수, 업로드, status
3. `fluidcrQuiescer` — REST 호출 + lock 대기 (약 150줄)
4. WorkloadCheckpoint 컨트롤러 — 하위 CR 생성, 값 찍어 내리기, status 롤업
5. `Prepare` 전 모드 배타성 검사

1~2번은 이미 동작하는 코드의 리팩터링이고, **3번이 실제로 새로 쓰는 부분**입니다.

---

## 설계 메모

- `mode`는 값이므로 필드입니다. 저장소는 종류가 다른 데이터라 kind가 될 수도
  있었지만, 필드 세 개를 위해 간접 참조를 하나 더 두는 값은 못 한다고 판단해
  인라인으로 두었습니다.
- 에이전트가 DaemonSet인 이유는 둘뿐입니다 — kubelet checkpoint 엔드포인트가
  노드별이고, system 모드가 `/var/lib/gcr-data`와 인터셉터 소켓에 hostPath로
  접근해야 합니다.
- 복원 측은 annotation 세 개만 읽습니다. 저장소에 인증이 필요한 경우 자격증명을
  네 번째 annotation으로 내리지 않고 Secret으로 Pod에 주입하는 것도 이 계약을
  세 줄로 유지하기 위해서입니다.

## 라이선스

Apache License 2.0 — [LICENSE](LICENSE) 참고.
