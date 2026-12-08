# graphin git 도구 설계

상태: **구현 (2026-12-08). §7의 결정은 모두 권고안으로 확정됐다. 구현하며 달라진 점은 §8에 있다.**

## 0. 목적과 범위

소유자 결정(2026-12-08):
- 탐색 에이전트는 Bash 없이 graphin과 기본 도구(Read·Grep·Glob)만으로 탐색을 끝낸다.
- git은 외부 git MCP 서버를 두지 않고 graphin의 도구로 직접 정의한다.
- 원격·PR 정보는 `gh`를 기본으로 하고, `gh`가 없거나 쓸 수 없으면 `git`으로 폴백한다.

범위는 **읽기 전용 탐색**이다. 커밋·푸시·체크아웃·fetch·PR 생성처럼 저장소나 원격을 바꾸는 동작은 넣지 않는다.

## 1. 사용 분석 — 탐색자는 git을 어디에 썼나

### 1.1 자료

| 출처 | 세션 | 서브에이전트 |
|---|--:|--:|
| nklcbdt(비공개 프로젝트) 실사용 | 24 | 1,486 |
| graphin 실사용 | 3 | 14 |

- Claude Code 트랜스크립트에 남은 Bash 호출에서 `git`·`gh` 호출을 뽑았다. 복합 명령(`&&`, `;`, `|`, `$(…)`)은 쪼갰다.
- `/tmp/graphin-*` 평가 런은 뺐다. 스냅샷이 `git archive`라 `.git`이 없다.
- graphin 쪽은 오래된 트랜스크립트가 정리돼 표본이 작다. 아래 수치는 nklcbdt 기준이다.
- 역할은 에이전트 유형으로 나눴다.
  - 탐색: `*-explorer`, `*-reviewer`, `Explore`, `general-purpose`, planner류
  - 구현: implementer, git-manager, dba, deployer, runtime-verifier 등
  - 메인 세션
- 쓰기 명령(add, commit, push, fetch, checkout, reset, stash 등)은 분류에서 뺐다.

### 1.2 얼마나 쓰나

- 탐색 에이전트 552개 중 **352개(64%)**가 git·gh 읽기 명령을 썼다. 읽기 호출은 7,388건이다.
- 구현 에이전트는 948개 중 866개가 썼다. 다만 대부분 작업 상태 확인과 머지 상태 조회다.

### 1.3 패턴 — 탐색 에이전트의 읽기 호출 7,388건

| 묶음 | 비중 | 에이전트 수 | 대표 모양(호출 수 / 에이전트 수) |
|---|--:|--:|---|
| **A. 무엇이 바뀌었나** (리뷰) | 42.4% | 254 | `git diff <base> -- <path>` 521/65, `git diff -- <path>` 193/37, `git diff <a>..<b> -- <path>` 186/18 + 112/14, `diff --stat` 841/194, `diff --name-only` 170/58, `show <sha> --stat` 109/36, `merge-base` 86/27 |
| **B. 다른 시점의 트리 읽기** | 22.4% | 100 | `git show <ref>:<path>` 1,060/56, `git grep -n <pat> <ref> -- <path>` 515/22, `git ls-tree [-r] --name-only <ref> <path>` 193/30, `cat-file -p <ref>:<path>` 10/5 |
| **C. 지금 어디에 있나** (상태) | 22.6% | 261 | `status --porcelain/-s` 845/209, `worktree list --porcelain` 194/61, `rev-parse [--short] <ref>` 229/64, `ls-files --others --exclude-standard` 160/49, `gh pr view` 47/13 · `pr checks` 27/9 · `pr list` 22/7 |
| **D. 어떻게 이렇게 됐나** (이력) | 9.0% | 169 | `log --oneline -n` 112/43, `log … -- <path>` 204/65, `log <a>..<b>` 37/14 + 10/4, `log --format=… -n` 29/13 |
| 그 밖 | 3.6% | — | CI 실행 조회, `archive`, `check-ignore` 등. 탐색이 아니라서 다루지 않는다 |

**드물게 쓰인 것**(탐색 에이전트, 호출 / 에이전트):

| 명령 | 사용 |
|---|---|
| pickaxe `log -S/-G` | 35 / 8 |
| `log -p` | 9 / 4 |
| `log --grep` | 4 / 2 |
| `log --follow` | 2 / 1 |
| `blame` | 2 / 1 |
| `log -L` | 0 |

- "이 코드가 왜 이렇게 됐나"를 줄 단위로 캐는 질문은 거의 없었다. 이력 조회는 대부분 "최근 커밋 몇 개"나 "이 파일의 최근 변경"이다.
- `gh`는 탐색 에이전트에서 PR 상태·체크·목록·diff 조회로 116건이다. `gh pr view --json`에서 많이 쓴 필드는 `state`, `headRefOid`, `baseRefName`, `body`, `title`, `files`다.

### 1.4 읽어 낸 것

1. **리뷰가 가장 크다(A).** 기준 커밋과 지금의 차이를 파일 단위로 좁혀 보는 흐름이다: `--stat` → 파일별 diff.
2. **다른 시점의 트리 읽기(B)는 graphin이 못 하는 일이다.** graphin 인덱스는 작업 트리만 담는다. 그래서 base 브랜치나 다른 worktree의 내용은 `show <ref>:<path>`와 `grep <ref>`로 읽었다.
3. **상태 확인(C)은 worktree 때문에 많다.** `worktree list --porcelain`은 61개 에이전트가 썼다. 인덱스가 어느 체크아웃을 따르는지, 지금 worktree가 그것과 어떤 파일에서 갈라졌는지를 알아내려는 호출이다.
4. **이력(D)은 얕다.** 최근 N개, 파일별 최근 변경, 구간 로그가 대부분이다.

## 2. 설계 원칙

1. **읽기 전용.** 허용한 하위 명령만 실행하고, fetch를 포함해 refs나 objects를 바꾸는 명령은 부르지 않는다.
2. **그래프와 잇는다.** graphin만 줄 수 있는 것을 우선한다.
   - 바뀐 줄 → 그 줄을 감싼 **단위(노드 id)**로 이어 준다. 바로 호출자 탐색으로 넘어갈 수 있다.
   - 심볼 → 그 심볼의 **줄 범위 이력**(`log -L`)을 준다. 에이전트가 직접 쓰기 어려워 0건이었던 기능이다.
3. **원격·PR 사실은 `gh`가 기본, 로컬 트리와 커밋은 `git`.**
   - `gh`는 푸시된 상태만 본다. 그래서 로컬 커밋 로그, 작업 트리 diff, 특정 시점의 파일 읽기는 `git`이 유일한 경로다.
   - PR 번호·제목·본문·상태·체크, 기본 브랜치, PR의 변경 파일은 `gh`가 먼저다. `gh`를 못 쓰면 `git`으로 근사한다(§4).
4. **출처를 밝힌다.** 응답의 각 부분에 `source="gh"|"git"`을 단다. 폴백했으면 `<degraded what="…" reason="…">`로 무엇을 못 얻었는지 적는다.
5. **12KB 안에서 접는다.** 기존 도구 계약 P6를 따른다(`docs/tool-contract-spec.md` §3.5). 접은 내용은 `<folded what="…">`로 알린다.
6. **도구 설명에 다른 graphin 도구 이름을 쓰지 않는다.** 기존 계약 P3다.
7. **안전.**
   - 셸을 거치지 않고 argv로 직접 실행한다.
   - ref는 `-`로 시작하면 거부하고 `rev-parse --verify --end-of-options`로 확인한다. 경로는 `--` 뒤에 둔다.
   - 환경 변수: `GIT_OPTIONAL_LOCKS=0`(사용자의 git과 index lock을 다투지 않게), `GIT_TERMINAL_PROMPT=0`, `GH_PROMPT_DISABLED=1`, 색상 끔.
   - 시간 제한: git 10초, gh 8초.

## 3. 도구 정의

새 도구 3개를 만들고, 기존 도구 2개에 `ref`를 더한다.

| 도구 | 묶음 | 덮는 비중 |
|---|---|--:|
| `git_changes` | A | 42.4% |
| `git_status` | C | 22.6% |
| `git_history` | D | 9.0% |
| `read_code(ref=…)`, `search_keyword(ref=…)` | B | 22.4% |
| 합계 | | **96.4%** |

### 3.1 `git_changes` — 두 시점 사이에 무엇이 바뀌었나

| 파라미터 | 뜻 | 기본값 |
|---|---|---|
| `base` | 기준 ref | 기본 브랜치와 HEAD의 merge-base |
| `head` | 비교 대상 ref | 작업 트리(staged·unstaged·untracked 포함) |
| `commit` | 커밋 하나의 변경(`<sha>^..<sha>`). `base`/`head`와 함께 쓰지 않는다 | — |
| `pr` | PR 번호. `base`/`head`/`commit`과 함께 쓰지 않는다 | — |
| `path` | 경로 접두 필터 | — |
| `detail` | `files` = 파일·증감·바뀐 단위 / `patch` = `path`로 좁힌 파일의 hunk | `files` |

응답 예시(모양만):
```
<changes base="origin/main" base_sha="3f2a1c0" head="worktree" source="git">
  <file path="internal/mcp/server.go" status="M" added="27" removed="4">
    <unit id="…" name="Server.withInstructions" lines="106-118" change="added"/>
    <unit id="…" name="Server.dispatch" lines="195-240" change="modified"/>
  </file>
  <file path="docs/new.md" status="??" added="42"/>
</changes>
<cost bytes="…"/>
```

- **바뀐 단위**: hunk의 줄 범위를 인덱스 노드에 겹쳐 그 줄을 감싼 단위를 찾는다.
  - `head`가 작업 트리일 때만 붙인다. 인덱스가 작업 트리를 따르기 때문이다.
  - 다른 `head`에서는 생략하고 그렇다고 알린다.
  - 삭제된 단위는 `change="removed"`와 base 쪽 줄 범위로 표시한다.
- **백엔드**
  - `pr`: `gh pr view <n> --json baseRefName,headRefOid,files,title` → 파일 목록. `patch`면 `gh pr diff <n>`. 그래프 연결은 head 커밋이 로컬에 있고 작업 트리와 같을 때만 한다.
  - 나머지: `git merge-base`, `git diff --numstat -M`, `git diff -U0`(단위 매핑용), `git ls-files --others --exclude-standard`.
- **폴백**: `gh`가 없을 때 `pr`은 `git ls-remote origin refs/pull/<n>/head`로 head sha를 얻는다.
  - 그 객체가 로컬에 있으면 merge-base부터 diff를 계산한다.
  - 없으면 오류와 `<hint>`로 `base`/`head`를 직접 넘기라고 안내한다. fetch는 하지 않는다.
- **접기 순서**: ① `patch`의 hunk 본문을 파일별 변경 줄 범위로 줄임 ② unit 목록을 파일당 개수로 줄임 ③ 파일 목록을 증감이 큰 순으로 남김.

### 3.2 `git_status` — 지금 어디에 있나

| 파라미터 | 뜻 | 기본값 |
|---|---|---|
| `worktree` | 상태를 볼 worktree 경로 | 워크스페이스 자신 |

돌려주는 것:
- 저장소 루트, 현재 브랜치, HEAD sha, upstream과 ahead/behind(로컬 추적 ref 기준, fetch 안 함)
- 기본 브랜치와 그것과의 merge-base
- staged·unstaged·untracked 파일. 개수는 전부, 목록은 상한까지
- **worktree 목록**: 각 경로·브랜치·HEAD
- **인덱스와 갈라진 파일**: graphin 인덱스는 워크스페이스 작업 트리를 따른다. 다른 worktree를 물으면 `git -C <wt> diff --name-only <워크스페이스 HEAD>` + 그 worktree의 untracked + 워크스페이스 자신의 미커밋 변경을 합쳐 "graphin 답이 이 worktree와 다를 수 있는 파일"로 준다.
- **현재 브랜치의 PR**: `gh pr view --json number,title,state,isDraft,baseRefName,headRefOid,statusCheckRollup`. 체크는 성공·실패·진행 중 개수만 준다.

백엔드와 폴백:
- 기본 브랜치: `gh repo view --json defaultBranchRef`가 먼저다. 폴백 순서는 `git symbolic-ref refs/remotes/origin/HEAD` → `main`/`master` 존재 여부.
- PR: `gh`가 없으면 생략하고 `<degraded what="pr">`로 알린다.

### 3.3 `git_history` — 어떻게 이렇게 됐나

| 파라미터 | 뜻 | 기본값 |
|---|---|---|
| `symbol` | 심볼 이름, `Type.method`, `path:line`, 노드 id | — |
| `path` | 파일이나 디렉터리 | — |
| `range` | `<a>..<b>` | — |
| `since` | 날짜 또는 기간 | — |
| `text` | 이 문자열을 더하거나 뺀 커밋(pickaxe) | — |
| `limit` | 커밋 수, 최대 50 | 10 |
| `detail` | `ids` = 커밋 줄 / `full` = 커밋 본문·바뀐 파일·PR 본문 | `ids` |

- `symbol`은 기존 참조 해석기(P4)로 파일과 줄 범위를 얻어 `git log -L <start>,<end>:<file> -s`로 그 단위의 이력을 준다. 단위가 미커밋 변경 중이면 HEAD 기준 줄 범위로 바꾼다.
- `path`만 주면 `git log --follow -- <path>`다. 디렉터리면 `--follow`를 붙이지 않는다.
- 커밋마다 sha, 날짜, 작성자, 제목, **PR**(번호·제목)을 준다.
- **PR 연결**: GraphQL 한 번(`gh api graphql`, 커밋 여러 개의 `associatedPullRequests`)으로 가져온다.
  - 폴백 1: 제목의 `(#N)`(squash merge)
  - 폴백 2: `Merge pull request #N` 메시지
  - 폴백으로 얻은 PR은 번호만 주고 `source="git"`을 단다.

### 3.4 `read_code`·`search_keyword`에 `ref` 추가 — 다른 시점의 트리

- `read_code(symbol=<path | path:line | path:a-b>, ref=<ref>)`: `git show <ref>:<path>`를 읽어 같은 형식으로 준다.
  - 경로가 디렉터리면 그 ref의 파일 목록을 준다(`ls-tree --name-only`).
  - v1은 이름·노드 id를 ref와 함께 받지 않는다. 받으면 경로로 다시 물으라는 `<hint>`를 준다.
  - v2 후보: ref의 blob을 같은 파서로 파싱해 이름으로 찾기.
- `search_keyword(pattern, ref=<ref>, path=…)`: 백엔드는 `git grep -n [-E] [-i] <pattern> <ref> -- <path>`이고 응답 모양은 같다.
  - 소유 노드 id는 그 파일이 ref와 작업 트리에서 같을 때만 붙인다.

## 4. `gh` 판정과 폴백

서버는 처음 쓸 때 한 번 판정하고 결과를 10분 동안 캐시한다.

| 판정 | 조건 | 결과 |
|---|---|---|
| `gh` 사용 | `gh`가 PATH에 있음, `gh auth status`가 0, `origin`이 GitHub 호스트(`github.com` 또는 `GH_HOST`) | 원격·PR 필드는 `gh` |
| `gh-not-installed` | PATH에 없음 | git 폴백 |
| `gh-not-authenticated` | 인증 안 됨 | git 폴백 |
| `not-github` | origin이 GitHub가 아님 | git 폴백, PR 기능 없음 |
| `gh-failed` | 시간 초과·네트워크·API 오류(이 호출만) | 그 응답만 git 폴백 |
| `no-git` | git이 없거나 저장소가 아님 | 세 도구가 `state="no-git"`과 `<hint>`로 답함. `ref` 인자는 거부 |

폴백했다고 실패한 것은 아니다. 응답은 얻은 만큼 돌려주고, 못 얻은 것은 `<degraded>`에 적는다.

## 5. 로딩 — 정할 것

- 지연 로드한 도구는 첫 턴에 보이지 않아 선택되지 않았다(0/108, `docs/effort-adoption-bench-design.md`).
- 탐색 에이전트의 64%가 git을 썼으므로 **세 도구를 처음부터 로드**하는 안을 권한다.
- 비용은 스키마 토큰이다. 설명을 기존 탐색 도구 수준(도구당 3~5줄)으로 쓰고, 구현 후 실측한다.

## 6. 검증 계획

1. **커버리지 재생.** §1의 모양별 표본(묶음당 20개)을 새 도구 호출로 바꿔 같은 질문에 답이 나오는지 확인한다. 목표는 96% 묶음 전부다.
2. **폴백 테스트.** `PATH`에서 `gh`를 뺀 경우, 인증이 없는 경우, origin이 GitHub가 아닌 경우, git이 없는 경우를 e2e로 돌린다.
3. **채택 측정.** 실험 2의 러너(`scripts/eval-adoption-intervention.py`)에 git이 필요한 태스크(리뷰·이력·다른 시점)를 더한다. 기준은 Bash `git` 사용률 감소와 품질 비열등이다. 이 태스크는 스냅샷 대신 `.git`이 있는 사본이 필요하다.

## 7. 열린 결정

1. 세 도구를 처음부터 로드할지(§5).
2. `ref` 지원을 기존 도구 확장으로 할지, 별도 도구(`git_read`)로 할지. 확장을 권한다: 에이전트가 이미 아는 도구이고 도구 수가 늘지 않는다.
3. `gh` 기본의 적용 범위. 이 초안은 원격·PR 사실에만 `gh`를 먼저 쓰고, 로컬 트리와 커밋은 `git`으로 읽는다. 로컬 상태까지 `gh`를 먼저 쓰면 푸시하지 않은 작업이 보이지 않는다.

## 8. 구현 기록 (2026-12-08)

소유자 결정(§7): 세 도구를 처음부터 로드한다. `ref`는 기존 도구를 확장한다. `gh`는 원격·PR 사실에만 먼저 쓴다.

**코드 위치**

| 위치 | 내용 |
|---|---|
| `internal/gitx` | 실행기(읽기 전용 허용 목록, argv 직접 실행, 시간 제한, 출력 상한), `gh` 판정·캐시, 파서, PR 조회와 폴백 |
| `internal/mcp/tools/git.go` | 세 도구와 `read_code`·`search_keyword`의 `ref` 경로 |
| `TestOnlyTheNavigationLoopLoadsUpFront` | 처음부터 로드하는 목록에 세 도구를 넣었다 |
| `TestGitDescriptionsStandAlone` | 설명 합계를 2,400바이트 이하로 묶고, 다른 graphin 도구 이름을 쓰지 않게 한다 |

**설계와 달라진 점**

1. **삭제된 단위는 v1에 넣지 않았다.** base 쪽 blob을 파싱해야 해서 미뤘다. 지워진 줄만 있는 파일은 증감 수만 보인다.
2. **`git_history`의 `detail="full"` 파일 목록은 두 번째 호출(`log --no-walk --name-status`)로 얻는다.**
   - `--follow`와 `--full-diff`는 함께 쓸 수 없고, `-L`은 파일 목록을 낼 수 없다.
   - 대신 경로로 좁힌 이력에서도 커밋의 전체 파일 목록이 나온다.
3. **`search_keyword(ref=…)`는 `context`와 `detail="full"`을 받지 않는다(v1).**
   - 소유 노드 id는 그 파일이 ref와 작업 트리에서 같을 때만 붙인다.
   - 다르면 `differs_from_working_tree="true"`로 표시한다.
4. **PR이 없으면 `git_status`가 `<pr none="true" source="gh">`를 낸다.** "PR 없음"과 "확인 못 함"이 구별되게 하려는 것이다.
5. **단위 목록의 범위.** 바뀐 단위는 head가 작업 트리일 때, 또는 head가 HEAD이고 그 파일이 작업 트리와 같을 때 붙인다. 그 밖에는 이유를 `<hint>`로 말한다.

**검증**

1. 단위 테스트
   - `internal/gitx` 10개: 쓰기 명령 거부, 옵션 모양 ref 거부, 상태·변경·hunk, log의 경로·구간·pickaxe·`-L`, ref에서 읽기·목록·grep, 하위 디렉터리 워크스페이스, 비저장소·git 없음, `gh` 판정 4가지(없음·비GitHub·미인증·정상)와 가짜 `gh` 응답
   - 도구 6개: 실제 인덱스와 임시 저장소 사용
   - `go test ./...` 전체 통과
2. 실환경 smoke(graphin 저장소의 사본, 실제 `gh`)
   - 기본 브랜치를 `gh`로 얻었다.
   - 커밋→PR을 GraphQL 한 번으로 얻었고 제목까지 왔다.
   - `pr=1`을 로컬 merge-base로 diff했다.
   - ref에서 읽기·검색이 됐다.
   - 호출마다 0.0~1.4초였다.

**남은 일**

- 채택 측정(§6의 3번)
- 스킬(`plugin/graphin-guide/skills/graphin/SKILL.md`)과 함께 릴리스
- rag 게이트 실측
