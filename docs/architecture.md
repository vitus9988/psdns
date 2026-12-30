# 내부 구조

psdns 의 디렉터리 구성, 모듈 의존 관계와 요청 한 건이 처리되는 흐름을 정리한다. 설계 *이유*(Why)는 해당 코드 주석에 있다 — 여기서는 **어떻게 연결되고 흐르는가**만 다룬다.

## 디렉터리

```
cmd/psdns           CLI 진입점 (resolve / proxy / run / update / gui / version)
cmd/psdns-gui       GUI 진입점 (Wails 데스크톱 앱 + 정적 프런트엔드, Node 불필요)
internal/config     런타임 설정
internal/doh        DoH 클라이언트 (RFC 8484)
internal/resolver   host -> IP 해석 (TTL 캐시, DoH 실패 시 OS 폴백)
internal/dnssrv     로컬 DNS 서버 (UDP/TCP -> DoH)
internal/proxy      HTTP CONNECT + SOCKS5 프록시 + Happy Eyeballs 다이얼(`dial.go`) + 투명 완화 릴레이(`relay.go`·`fragcache.go`)
internal/frag       ClientHello 파싱 및 분할 전략
internal/supervisor 서버 start/stop 오케스트레이션 (GUI가 구동)
internal/gui        Wails 바인딩 (App·세션·설정·트레이·시스템 프록시·자동 실행·업데이트)
internal/uiconfig   GUI 설정 DTO ↔ config 변환·검증
internal/sysproxy   시스템 웹 프록시 자동 설정/복원 (GUI 전용, OS별)
internal/privhelper macOS `둘 다` 모드용 세션 범위 권한 헬퍼 (`:53` DNS·`networksetup`, GUI 전용)
internal/autostart  OS 로그인 자동 실행 등록/조회/경로 동기화 (GUI 전용, OS별)
internal/selfupdate GitHub Releases 자동 업데이트 (확인·검증·교체)
internal/relaunch   GUI 업데이트 후 재실행 핸드오프
docs/               설계 문서 (구조·릴리즈·측정·우회 전략 로드맵)
scripts/            크로스 빌드·패키징·릴리즈·벤치마크 스크립트
.github/workflows   CI(ci.yml) · 릴리즈 자동화(release.yml, 태그 push·OS별 매트릭스)
```

## 모듈 의존 관계

차단 우회 코어(`proxy`·`frag`·`resolver`·`dnssrv`·`doh`)는 순수 유저스페이스 소켓만 쓰며 `CGO_ENABLED=0` 으로 빌드된다. GUI 전용 패키지는 CLI 가 import 하지 않으며, cgo(Wails·트레이)는 `internal/gui` 에만 있다. `selfupdate` 는 CLI(`psdns update`)와 GUI 가 함께 쓴다.

```mermaid
flowchart TD
    subgraph entry["진입점"]
        CLI["cmd/psdns<br/>resolve · proxy · run · update · gui · version"]
        GUIBIN["cmd/psdns-gui"]
    end

    subgraph core["차단 우회 코어 (순수 유저스페이스 · CGO-free)"]
        PROXY["internal/proxy<br/>HTTP CONNECT · SOCKS5 · 평문 · relay"]
        FRAG["internal/frag<br/>ClientHello 파싱 · 분할"]
        RESOLVER["internal/resolver<br/>host→IP · TTL 캐시 · OS 폴백"]
        DNSSRV["internal/dnssrv<br/>로컬 DNS UDP/TCP"]
        DOH["internal/doh<br/>DoH 클라이언트 (RFC 8484 · hedged 폴백)"]
        CONFIG["internal/config<br/>런타임 설정"]
    end

    SELFUP["internal/selfupdate<br/>릴리즈 자동 업데이트 (CLI·GUI 공용)"]

    subgraph guionly["GUI 전용 (CLI 미사용 · cgo 는 internal/gui 만)"]
        GUI["internal/gui<br/>Wails 바인딩 · 트레이 · 닫기"]
        SUP["internal/supervisor<br/>start/stop 오케스트레이션"]
        UICONF["internal/uiconfig<br/>UI DTO ↔ config"]
        SYSPROXY["internal/sysproxy<br/>OS 웹 프록시 설정/복원"]
        PRIVHELP["internal/privhelper<br/>macOS 세션 권한 헬퍼 (:53·networksetup)"]
        AUTOSTART["internal/autostart<br/>OS 로그인 자동 실행"]
        RELAUNCH["internal/relaunch<br/>업데이트 후 재실행"]
    end

    CLI --> DNSSRV
    CLI --> PROXY
    CLI --> RESOLVER
    CLI --> DOH
    CLI --> SELFUP
    GUIBIN --> GUI
    GUIBIN --> PRIVHELP
    GUIBIN --> AUTOSTART
    GUIBIN --> RELAUNCH
    GUIBIN --> SELFUP
    GUI --> SUP
    GUI --> UICONF
    GUI --> SYSPROXY
    GUI --> PRIVHELP
    GUI --> AUTOSTART
    GUI --> SELFUP
    GUI --> RELAUNCH
    PRIVHELP --> DNSSRV
    PRIVHELP --> DOH
    PRIVHELP --> SYSPROXY
    SUP --> DNSSRV
    SUP --> PROXY
    SUP --> RESOLVER
    SUP --> DOH
    PROXY --> RESOLVER
    PROXY --> FRAG
    PROXY --> CONFIG
    RESOLVER --> DOH
    DNSSRV --> DOH
    FRAG --> CONFIG
    UICONF --> CONFIG
    UICONF --> DOH
```

`internal/config` 는 CLI·`gui`·`privhelper`·`supervisor` 도 import 하지만 화살표는 생략했다.

## 흐름 (a): 브라우저 HTTPS → HTTP CONNECT 프록시 (DNS + SNI 동시 우회)

`proxy` 가 클라이언트↔업스트림 TCP 를 종단 분리하므로 업스트림으로 나가는 세그먼트 경계를 완전히 제어한다. 이름 해석은 프록시 내부에서 DoH 로 처리해 위조 DNS 를 거치지 않는다.

```mermaid
sequenceDiagram
    participant B as 브라우저
    participant H as HTTPProxy.handle<br/>(proxy/http.go)
    participant R as resolver.Resolve
    participant D as doh.Exchanger<br/>(hedged 폴백)
    participant U as 대상 서버

    B->>H: CONNECT target:443
    H->>R: handleConnect → dialUpstream(target)
    R->>D: A/AAAA 질의 (캐시 미스 시)
    D-->>R: IP 목록 (DoH over HTTPS → 1.1.1.1)
    opt DoH 가 주소를 못 줌 (사내망·.local·SERVFAIL)
        Note over R: SystemLookup — OS resolver 로 재조회 (캐시 안 함)
    end
    R-->>H: IPs
    H->>U: Happy Eyeballs 병렬 TCP dial (proxy/dial.go, 전패 시 OS 폴백 1회)
    H-->>B: 200 Connection Established
    B->>H: TLS ClientHello (첫 레코드)
    Note over H: relayWithFallback (proxy/relay.go · fragcache.go):<br/>readFirstRecord → frag.WriteFirst(split/tls-record)
    H->>U: 세그먼트 1 (SNI 앞부분)
    H->>U: 세그먼트 2 (SNI 뒷부분)
    opt 정상 서버/WAF가 분할 거부 (0바이트 절단·Fatal Alert)
        Note over H: redial 후 완화 재시도 (tls-record → split → none)<br/>ServerHello(0x16) 수신 시에만 호스트 캐시
    end
    Note over U: 경로상 DPI 가 평문 SNI 파싱 실패
    U-->>B: 이후 양방향 io.Copy (verbatim)
```

평문 HTTP(비-CONNECT)는 `handlePlain` 으로 분기해 origin-form 재작성 후 DoH 해석·릴레이만 한다 — TLS 가 없어 분할 경로를 타지 않는다.

## 흐름 (b): DNS 질의 → 로컬 리졸버 → DoH (DNS 위조 우회)

```mermaid
sequenceDiagram
    participant OS as OS 리졸버
    participant S as dnssrv.handle<br/>(dnssrv/server.go)
    participant D as doh.Exchange
    participant C as DoH 서버 (1.1.1.1)

    OS->>S: DNS 질의 (UDP/TCP :53)
    S->>D: Exchange(req)
    D->>C: POST /dns-query (application/dns-message)
    C-->>D: DNS 응답
    D-->>S: *dns.Msg
    Note over S: resp.Id = req.Id 보존
    S-->>OS: 응답 (통신사 DNS 미경유)
```


> 측정 지점(지연·캐시 적중·프로파일링)은 [measurements.md](measurements.md), 향후 우회 전략 로드맵은 [bypass-roadmap.md](bypass-roadmap.md) 참고.
