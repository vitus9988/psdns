# AGENTS.md

psdns — 개인용 크로스플랫폼 DNS·SNI 차단 우회 도구(Go 1.24 CLI + Wails v2.12.0 GUI).
코드·문서로 알 수 있는 상세 설명은 중복하지 않고, **항상 지켜야 할 제약·불변식·운영 함정·문서 포인터**만 유지한다.

## 찾아갈 곳 (SSOT)

- 사용법·플래그·빌드(사용자용): `README.md` (내부 구현 설명 금지)
- 디렉터리·모듈 의존·요청 흐름: `docs/architecture.md`
- 릴리즈 절차·브랜치 보호·macOS 서명: `docs/release.md`
- 벤치마크·프로파일링·현장 측정: `docs/measurements.md`
- 향후 우회 전략 제약·로드맵: `docs/bypass-roadmap.md`
- CI 게이트: `.github/workflows/ci.yml` · `.github/workflows/release.yml`
- 릴리즈 스킬: `.agents/skills.json` → `.claude/skills/release-test/SKILL.md`, `.claude/skills/release-main/SKILL.md`
- 코드 지식 그래프: `graphify-out/GRAPH_REPORT.md` (gitignore, 참조 전 `Built from commit` vs `git rev-parse HEAD` 대조; 오래됐으면 `graphify update .` 실행)

## 핵심 아키텍처 제약 & 불변식

1. **순수 유저스페이스 우회 코어 + `CGO_ENABLED=0`**
   - 우회 기법은 일반 TCP 소켓 `write`만 사용한다. raw socket·커널 확장·드라이버·방화벽 후킹·IP TTL 조작·가짜 패킷 주입은 도입 금지.
   - `cgo`(Wails·트레이)는 `cmd/psdns-gui`·`internal/gui`에만 격리한다. 우회 코어와 CLI(`cmd/psdns`)는 `CGO_ENABLED=0` 크로스 컴파일을 유지하며 GUI 전용 패키지를 import하지 않는다.
   - **제약 범위 구분**: UI 셸(Wails), OS 사용자수준 설정(`internal/sysproxy`, `internal/autostart`), 그리고 macOS `둘 다` 모드(`ModeRun`)용 세션 범위 권한 분리 헬퍼(`internal/privhelper`, `psdns-gui --priv-helper`, `:53` + `networksetup` 전용)는 우회 기법이 아니므로 위 금지와 무관하다.
2. **기본 전략·기본 DoH 불변**
   - SNI 우회가 특정 회선에서 안 통하는 것은 버그가 아니다. 새 우회 전략은 `none|split|tls-record`와 병렬 opt-in으로만 추가하고 `config.Default()`(`FragSplit`, 수동 GUI 기본 `ModeProxy`)를 바꾸지 않는다.
   - 기본 DoH는 IP 리터럴(`https://1.1.1.1/dns-query`)을 유지한다(DoH 연결에 SNI 비노출 + 부트스트랩 DNS 불필요).
   - `prefs.json` 등 디스크 설정에는 기본값 개선 대상 필드(`DoHURL`·타임아웃·포트)를 고정 저장하지 않는다.
3. **자동 실행(`--autostart`) 확정 정책**
   - OS 로그인 자동 실행(`--autostart`) 진입 시에만 최강 프리셋(`ModeRun` + `FragTLSRecord` + `SetSystemProxy=true`)을 자동 선택한다(수동 GUI·CLI 기본값 불변).
   - 업데이트 후 재실행(`App.restart`)은 `--autostart`를 제거해 창을 표시한다.
   - 트레이 숨김(`StartHidden`) 자동 시작 중 실패·권한 취소·부분 실패·프록시 충돌·`RecoverStale` 실패가 발생하면 반드시 `revealWindow()`로 창을 열어 알린다.
   - macOS LaunchAgent plist에는 `AbandonProcessGroup=true`(업데이트 재실행 자식 생존)를 유지하고, `Enable()` 시 `launchctl bootstrap`을 호출하지 않는다(이중 실행 방지).
4. **오학습·인터넷 단절·포트 충돌 방지**
   - `internal/proxy/fragcache.go`: 완화 전략(`tls-record → split → none`)은 실제 TLS Handshake(`0x16`) 응답 수신 시에만 캐시한다. 차단/실패 연결은 절대 캐시하지 않는다.
   - `internal/resolver`: DoH 네트워크 오류·타임아웃·`SERVFAIL`로 OS 폴백한 결과는 캐시하지 않으며, `Fallback`은 `dnssrv` 경로에 연결하지 않는다.
   - 기동 순서(`instance.lock` → `sysproxy.RecoverStale()` → `autostart.Sync()`)와 코드 주석의 `"제거 금지"`·`"되돌리지 말 것"`·`MUST NOT` 가드는 이유를 확인하기 전에 삭제·단순화하지 않는다.
   - macOS `privhelper`는 `sysproxy-backup.json`을 건드리지 않는다(비-root GUI가 `<UserConfigDir>/psdns/` 소유권 유지).

## CI · 릴리즈 · 교차 OS 운영 규칙

- **로컬 CI 미러 (zsh 배열 문법 사용)**:
  ```sh
  pkgs=(${(f)"$(go list ./... | grep -vE '/(cmd/psdns-gui|internal/gui)$')"})
  gofmt -l .
  go vet $pkgs && GOOS=windows go vet $pkgs && GOOS=linux go vet $pkgs
  go test -race $pkgs && go test -race ./internal/gui/... ./cmd/psdns-gui/...
  ```
- **동기화 체크리스트**:
  - 비-GUI 패키지 추가 시 `.github/workflows/ci.yml`·`release.yml` 두 곳의 `golangci-lint` 패키지 목록과 커버리지 하한(`84.0%`)을 함께 맞춘다.
  - OS 전용 상수·테스트 심볼은 반드시 빌드 태그 파일(`*_darwin.go`·`*_windows.go`·`*_linux.go`)에 둔다(`ubuntu-latest` CI `unused` 에러 방지).
  - `go.mod` Go 버전 ↔ `README.md`, Linux apt 의존성 ↔ `release.yml`·`README.md`, Wails 버전 3자(`release.yml`·`README.md`·`go.mod`) 동기화.
- **릴리즈 거버넌스**: 정식 릴리즈(`vX.Y.Z`) 게시 및 구버전 GitHub Release/태그 삭제는 **사용자 명시 요청·동의 후에만** 수행하며, 태그 push 전 3-OS `ci.yml` 통과를 확인한다. (`gh run list --commit`은 40자 전체 SHA 필요, `gh release view --json`은 `isLatest` 미지원.)

## 런타임 컨텍스트·응답 위생

- 기본 응답 언어는 **한국어**(사용자 전환 시 추종).
- 300줄 이상 파일(`app.js`, `app.go`, `relay.go`, `format.go`, `resolver.go` 등)은 `grep -rn`(또는 `rg -n`)으로 위치 확인 후 범위 지정 `read_file`을 우선한다.
- 테스트·빌드 출력은 실패/요약 위주로 필터링하고, 장시간 세션은 컨텍스트 `120K~150K` 구간에서 선제 `/compact`를 권장한다.
