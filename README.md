# PrintBridge

USB 프린터를 물린 SBC(오드로이드 등)의 CUPS 프린터를, 같은 망은 물론 **VPN 너머 다른 망에서도
AirPrint 프린터로 쓰게 해 주는** 중계 서버입니다. 프린터 관리 화면(CUPS 웹)과 웹 스캔도 함께 제공합니다.

- 아이폰·아이패드·맥에서 드라이버 설치 없이 양쪽 망 모두 무선 인쇄
- CUPS 관리 화면을 양쪽 망에서 그대로 사용 (밝은/어두운 테마, 휴대폰 화면 지원)
- 웹에서 스캔하고 PDF/JPEG/PNG로 내려받기
- 관리 잠금 토글: 기본은 로그인 없이 전부 사용, 켜면 프린터 추가·삭제·설정 변경만 로그인 필요

## 구성

```
          망 A (SBC가 있는 곳)                               망 B (원격)
 ┌──────────────────────────────────┐             ┌──────────────────────────────────┐
 │ iPhone/Mac ──AirPrint──┐         │             │         ┌──AirPrint── iPhone/Mac │
 │                        ▼         │             │         ▼                        │
 │  오드로이드                       │             │  릴레이 (PVE LXC/VM 등)          │
 │   CUPS + Avahi  (인쇄, 망 A 광고)  │◀── VPN ────▶│   printbridge relay              │
 │   printbridge   (스캔, 관제 화면)  │             │   (망 B 광고, 인쇄·관제·스캔 중계)  │
 │   │ USB                          │             │                                  │
 │   ▼                              │             │                                  │
 │  Epson L3206                     │             │                                  │
 └──────────────────────────────────┘             └──────────────────────────────────┘
```

AirPrint 광고(mDNS)는 같은 망 안에서만 퍼지고 VPN을 넘지 못합니다. 그래서 망 B 안에 작은 릴레이 장비를 두고,
그 릴레이가 프린터를 **자기 주소로** 광고하면서 받은 요청을 VPN으로 SBC에 넘깁니다. 망 B의 기기는 VPN 설정
없이 로컬 프린터처럼 씁니다. 연결은 항상 릴레이가 SBC로 겁니다.

| 장비 | 하는 일 |
|---|---|
| SBC | CUPS가 USB 출력, 드라이버, Apple 기기용 변환, 망 A 광고를 담당. printbridge는 스캔 서비스와 망 A용 관제 화면을 띄움 |
| 릴레이 | printbridge가 SBC의 CUPS를 1:1로 비춤. 공유 프린터를 찾아 망 B에 광고하고 인쇄·스캔을 중계하며, 망 B용 관제 화면을 띄움 |

프린터·스캐너 드라이버는 SBC에만 설치합니다. printbridge는 IPP만 다루므로 다른 프린터도 CUPS에서 공유만 하면
그대로 중계됩니다.

## 준비

- SBC: Debian/Ubuntu 계열(Armbian, Ubuntu for Odroid 등), 프린터 USB 연결
- 릴레이: 망 B의 Debian/Ubuntu 장비. PVE의 LXC나 VM, 라즈베리파이 등 무엇이든 되며,
  **망 B LAN에 브리지된** 네트워크 인터페이스가 있어야 함 (NAT 뒤에서는 AirPrint 광고가 망 B에 닿지 않음)
- VPN: 릴레이에서 SBC로 631, 8632 포트에 닿을 것. VPN에 붙는 건 릴레이 하나면 됩니다.
  릴레이가 망 A의 VPN에 붙어 SBC의 내부망 주소로 닿는 구성이면 그 내부망 주소를 씁니다.
  망 B의 기기는 VPN 없이 릴레이에만 접속하고, 페이지·인쇄·스캔은 릴레이가 SBC에서 받아 전달합니다.

설치 스크립트에 환경에 맞는 값을 옵션으로 넘기면 설정 파일에 그대로 들어갑니다.
아래 명령의 값은 예시이니 자기 환경의 값으로 바꿔 실행하세요.

| 옵션 | 의미 | 예 |
|---|---|---|
| `--sbc-ip` | 릴레이가 SBC에 접속할 주소. SBC의 VPN 주소 또는 내부망 주소 중 릴레이에서 `ping`이 되는 것 | `10.8.0.1`, `192.168.0.20` |
| `--allow` | SBC가 받아 줄 릴레이 쪽 대역 (CIDR, SBC만). 보통 VPN 클라이언트 대역. VPN 서버가 NAT를 하면 SBC에는 VPN 서버(공유기)의 내부망 주소로 보이므로 그 주소 | `10.8.0.0/24`, `192.168.1.0/24` |
| `--interface` | (선택, 릴레이만) 광고할 인터페이스를 직접 지정. 생략하면 내부망에 붙은 인터페이스를 자동으로 고름 | `eth0` |

## 설치

### 1. SBC (오드로이드)

```sh
curl -fsSL https://github.com/nveloper/PrintBridge/releases/download/latest/install.sh -o install.sh
sudo sh install.sh sbc --sbc-ip 10.8.0.1 --allow 10.8.0.0/24
sudo systemctl start printbridge

lp -d "$(lpstat -e | head -1)" /usr/share/cups/data/testprint
scanimage -L
```

`install.sh sbc`가 하는 일: CUPS·드라이버·SANE 설치, USB 프린터 탐지, 드라이버 선택, 공유 큐 생성,
프린터 공유 켜기, 릴레이 쪽 대역 허용, 로그인 없이 쓰도록 CUPS 설정, printbridge 서비스 등록.

### 2. 릴레이 (PVE LXC/VM 등)

```sh
curl -fsSL https://github.com/nveloper/PrintBridge/releases/download/latest/install.sh -o install.sh
sudo sh install.sh relay --sbc-ip 10.8.0.1
printbridge -config /etc/printbridge/config.toml -probe
sudo systemctl start printbridge
```

### 3. 확인

- SBC에서 테스트 페이지가 인쇄되고, `scanimage -L`에 스캐너가 나오는지
- 릴레이의 `-probe` 출력에 프린터 이름과 `pdl=application/pdf,image/urf`가 나오는지
- 망 B의 아이폰에서 인쇄 메뉴를 열면 프린터가 보이는지
- 관제 화면이 열리는지
  - SBC: `https://<SBC IP>:8631/`
  - 릴레이: `https://<릴레이 IP>:8631/`
  - 자체 서명 인증서라 처음 한 번 브라우저 경고가 뜹니다.

문제가 있으면 해당 장비에서 `journalctl -u printbridge -n 50`을 확인합니다.

### 업데이트

설치 때와 같은 `sudo sh install.sh sbc` 또는 `sudo sh install.sh relay`를 다시 실행합니다.
설정은 그대로 두고 프로그램만 바꾼 뒤 재시작합니다. `sbc`도 옵션 없이 실행하면 프린터 큐, 허용 대역, 관리 잠금을
건드리지 않습니다. 프린터 설정까지 다시 하려면 `--allow` 같은 옵션을 함께 주거나
`sudo sh /usr/share/printbridge/deploy/sbc-setup.sh --allow <VPN 대역>`을 실행합니다.

### 처음부터 다시 설치

설정을 지우고 새로 만들려면 `--reset`을 붙입니다. 예를 들어 릴레이는:

```sh
curl -fsSL https://github.com/nveloper/PrintBridge/releases/download/latest/install.sh -o install.sh
sudo sh install.sh relay --reset --sbc-ip 10.8.0.1
printbridge -config /etc/printbridge/config.toml -probe
sudo systemctl start printbridge
```

서비스를 멈추고 기존 설정(`/etc/printbridge`)과 상태(인증서, 스캔 파일; `/var/lib/printbridge`)를
`*.old-<날짜>`로 옮긴 뒤 옵션 값으로 새 설정을 만듭니다. 옛 것이 필요 없으면 그 폴더를 지우면 됩니다.
인증서가 새로 만들어지므로 브라우저 경고가 다시 한 번 뜹니다.

## 사용

### 인쇄

애플 기기에서 공유 → 프린트를 누르면 프린터가 보입니다. 위치(Location)는 CUPS에 적은 값이 표시되며,
관리 화면의 프린터 → Administration → Modify Printer에서 바꿀 수 있습니다.

### 관제 화면

SBC와 릴레이 모두 8631 포트로 엽니다. 631 포트는 인쇄(AirPrint)용입니다.

| 장비 | 주소 |
|---|---|
| SBC | `https://<SBC IP>:8631/` |
| 릴레이 | `https://<릴레이 IP>:8631/` |

첫 화면(Home)은 PrintBridge 화면입니다.

- 이 장비의 역할(프린트 서버 / 릴레이), 광고하는 인터페이스, 프린트 서버 연결 상태, 관리 잠금 상태
- 프린터마다 상태(Ready·Printing·Stopped), 대기 작업 수, AirPrint 사용 가능 여부
- **이 망에서 쓰는 이름**: 프린터 카드의 *Name on this network*에서 바꿉니다
- Scan, Jobs, Administration(CUPS 설정) 바로가기

Printers, Jobs, Administration은 CUPS 화면이며 드라이버, 프린터 추가·수정, 공유, 관리 잠금은 그쪽에서 합니다.

#### 프린트 헤드 관리 (Epson)

SBC 관제 화면의 Epson 프린터 카드에 **Nozzle check**(노즐 점검 패턴 인쇄)와 **Head cleaning**(헤드 청소) 버튼이
있습니다. CUPS의 ESC/P-R 드라이버에는 없는 기능으로, Gutenprint `escputil`과 같은 Epson 리모트 명령을 CUPS 큐에
raw 작업으로 보냅니다. 인쇄 중이면 그 뒤에 차례대로 실행됩니다.

- 노즐 점검을 먼저 인쇄해 보고, 패턴에 빠진 줄이 있을 때만 청소합니다. 청소는 잉크를 씁니다.
- 관리 잠금이 켜져 있으면 관리자 로그인이 필요합니다.
- 릴레이 화면에는 나오지 않습니다.
- 파워 클리닝(강력 청소)은 공개된 명령이 확인되지 않아 넣지 않았습니다.

#### 망마다 다른 프린터 이름

AirPrint 목록과 프린터 정보의 Name에 보이는 이름을 망마다 따로 정할 수 있습니다.

- **릴레이(망 B)**: 릴레이 관제 화면에서 바꾼 이름은 그 망에서만 쓰입니다. SBC의 이름은 바뀌지 않습니다.
  비우면 SBC의 이름을 따릅니다. 바꾸면 바로 다시 광고하며, 릴레이의 `/var/lib/printbridge/names.json`에 저장되어
  재시작해도 유지됩니다.
- **SBC(망 A)**: SBC 관제 화면에서 바꾸면 CUPS의 프린터 설명(Description)이 바뀝니다. 망 A는 CUPS가 광고하므로
  이 이름이 망 A의 이름이 되고, 자기 이름을 정하지 않은 릴레이도 이 이름을 따릅니다.

관리 잠금이 켜져 있으면 이름을 바꿀 때 CUPS 관리자 로그인을 요구합니다.

설정 파일의 `names`로 릴레이의 기본 이름을 정해 둘 수도 있습니다. 화면에서 정한 이름이 우선합니다.

```toml
[[upstream]]
url = "ipps://10.8.0.1:631"
names = { "EPSON_L3206" = "거실 프린터 (원격)" }
```

### 스캔

상단의 **Scan** 메뉴에서 스캐너·급지 방식·색상·해상도·용지 크기·파일 형식을 고르고 Scan을 누릅니다.
결과는 목록에 쌓이고 Download로 내려받거나 Delete로 지웁니다. 파일은 지울 때까지 SBC에 남습니다
(`/var/lib/printbridge/scans`).

### 접근 권한 (관리 잠금)

Administration 화면 맨 아래의 **Administration lock** 토글로 바꿉니다.

| | 잠금 꺼짐 (기본) | 잠금 켜짐 |
|---|---|---|
| 인쇄, 스캔, 목록 보기 | 로그인 없음 | 로그인 없음 |
| 프린터 일시정지·재개, 작업 취소, 테스트 페이지 | 로그인 없음 | 로그인 없음 |
| 프린터 추가·삭제·수정, 서버 설정 변경 | 로그인 없음 | 로그인 필요 |
| 잠금 토글 | 누구나 켤 수 있음 | 끄려면 로그인 필요 |

로그인 계정은 SBC의 리눅스 계정 중 `lpadmin` 그룹에 속한 사용자입니다.

```sh
sudo usermod -aG lpadmin <계정>
```

SBC에서 직접 바꿀 수도 있습니다.

```sh
sudo printbridge cups-access status
sudo printbridge cups-access open     # 또는 lock
sudo systemctl restart cups
```

CUPS 관리 화면의 Server Settings에서 Change Settings를 누르면 CUPS가 접근 규칙을 다시 써서 로그인을
요구할 수 있습니다. 그때는 위의 `cups-access open`을 다시 실행합니다.

## 설정 파일

`/etc/printbridge/config.toml` (처음 설치할 때 예시가 깔림. 원본: `deploy/config.example.toml`, `deploy/config.sbc.example.toml`)

| 항목 | 의미 |
|---|---|
| `interfaces` | AirPrint 광고를 낼 인터페이스. 생략하면 내부망 인터페이스를 자동으로 고름(VPN·도커 등 제외). 고른 결과는 시작 로그에 `advertising on ...`으로 나옴 |
| `tls` | 같은 포트에서 `ipps://`, `https://` 제공 (기본 `true`) |
| `theme` | 관제 화면 테마 (기본 `true`) |
| `state_dir` | 인증서·스캔 파일 위치 (기본 `/var/lib/printbridge`) |
| `[scan]` `listen` | 스캔 서비스 주소. 인증이 없으므로 릴레이가 접속하는 주소나 루프백에만 |
| `[scan]` `dir` | 스캔 파일 보관 위치 (기본 `<state_dir>/scans`) |
| `[[upstream]]` `url` | 중계할 CUPS 서버 (`ipps://<SBC 주소>:631`) |
| `[[upstream]]` `listen` | 이 장비에서 열 포트 (기본 `:631`) |
| `[[upstream]]` `printers` | 광고할 큐. 생략하면 CUPS에서 공유된 큐를 자동으로 찾음 |
| `[[upstream]]` `names` | 이 망에 광고할 이름(별칭). 큐 이름별로 지정, SBC의 CUPS 이름과 별개. 관제 화면에서 정한 이름이 우선. 예: `names = { "EPSON_L3206" = "거실 프린터 (원격)" }` |
| `[[upstream]]` `scan_url` | 스캔 서비스 주소. 지정하면 Scan 메뉴가 생김 |
| `[[upstream]]` `advertise` | `false`면 광고하지 않음 (SBC에서는 CUPS가 이미 광고하므로 `false`) |

설정을 바꾼 뒤에는 `sudo systemctl restart printbridge`.

## 프린터별 참고

### Epson L3206

범용 Epson 드라이버(`printer-driver-escpr`) 목록에 L3200/L3210 시리즈 항목이 없어서, 설치 스크립트는
같은 본체의 **L3250 Series** 드라이버를 대신 씁니다. 다른 항목을 쓰려면:

```sh
sudo sh /usr/share/printbridge/deploy/sbc-setup.sh --ppd "L3110 Series" --allow 10.8.0.0/24
```

이미 잘 인쇄되는 CUPS 큐가 있다면 새로 만들 필요 없이 공유만 켜면 됩니다.

```sh
sudo cupsctl --share-printers --remote-admin
sudo lpadmin -p <큐 이름> -o printer-is-shared=true
sudo printbridge cups-access -allow @LOCAL,10.8.0.0/24 open && sudo systemctl restart cups
```

### 스캐너

`scanimage -L`에 아무것도 나오지 않으면 해당 모델의 SANE 드라이버가 필요합니다(Epson은 `epsonscan2`).
여기에 보이면 관제 화면의 Scan에서도 보입니다.

## 동작 방식

- **주소 재작성**: 경로는 그대로 두고 호스트만 바꿉니다
  (`ipp://<릴레이>:631/printers/X` ↔ `ipp://<SBC>:631/printers/X`).
  IPP 메시지 안의 URI, HTTP 리다이렉트, HTML 링크에 적용하며 인쇄 데이터는 그대로 흘려보냅니다.
- **광고 유지**: 30초마다 CUPS의 공유 큐와 속성을 확인해 광고를 맞춥니다. VPN이 끊겨 3번 연속 실패하면
  광고를 내리고, 복구되면 다시 올립니다.
- **테마**: CUPS 페이지가 불러오는 `/cups.css`만 내장 스타일로 바꾸고, 메뉴에 PrintBridge 이름과 Scan을
  추가합니다. 글꼴(Google Sans Flex, Noto Sans KR)은 프로그램에 내장되어 인터넷 없이 동작합니다.
- **스캔**: SBC에서 SANE의 `scanimage`를 실행하고, 릴레이는 `/scan/`을 SBC로 넘깁니다.

## 한계

- 망 B의 모든 요청은 CUPS에게 릴레이의 주소 하나로 보입니다.
- 릴레이에서 SBC 구간은 TLS 인증서를 검증하지 않습니다. VPN 위에서 쓰는 것을 전제로 합니다.
- 스캔은 한 번에 한 장, 파일 하나입니다. 관제 화면에 닿는 사람은 모든 스캔 파일을 보고 지울 수 있습니다.
- VPN에 직접 접속한 기기(외부의 아이폰 등)에서는 AirPrint 자동 탐색이 되지 않습니다.

## 개발

```sh
go test ./...
go build -o printbridge ./cmd/printbridge
```

`main`에 푸시하면 GitHub Actions가 `amd64`, `arm64`, `armv7`, `armv6`용으로 빌드해
[latest 릴리스](https://github.com/nveloper/PrintBridge/releases/tag/latest)에 올립니다.

글꼴: Google Sans Flex, Noto Sans KR — SIL Open Font License 1.1 (`internal/bridge/theme/fonts/`).
