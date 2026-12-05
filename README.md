# PrintBridge

USB 프린터를 물린 SBC의 CUPS 큐를, VPN 너머 다른 망에서도 AirPrint 프린터로 보이게 하는 릴레이.

mDNS(Bonjour)는 링크 로컬 멀티캐스트라 L3 VPN을 넘지 못한다. 그래서 원격 망 안에
작은 프로세스(PVE LXC/VM)를 두고, 그 프로세스가 프린터를 **자기 주소로** 광고하면서
IPP 트래픽을 VPN을 통해 SBC로 넘긴다. 원격 망의 기기는 VPN 설정 없이 로컬 프린터처럼 쓴다.

```
        망 A (SBC가 있는 곳)                          망 B (원격)
 ┌────────────────────────────┐             ┌──────────────────────────────┐
 │ iPhone/Mac ─mDNS/IPP─┐     │             │      ┌─mDNS/IPP─ iPhone/Mac   │
 │                      ▼     │             │      ▼                        │
 │  SBC: CUPS + Avahi         │◀── VPN ────▶│  LXC: printbridge             │
 │   │  (드라이버, URF/PDF 변환)│   IPP       │   (mDNS 광고 + IPP 릴레이)     │
 │   ▼ USB                    │             │                              │
 │  Epson L3206               │             │                              │
 └────────────────────────────┘             └──────────────────────────────┘
```

역할 분담:

| 구성 요소 | 하는 일 |
|---|---|
| SBC의 CUPS | USB 출력, 드라이버(ESC/P-R 등), Apple Raster(`image/urf`)·PDF 변환, 작업 큐. 망 A의 AirPrint 광고는 CUPS+Avahi가 직접 한다. |
| printbridge (망 B) | SBC의 CUPS 서버를 로컬 포트에 **1:1로 비춘다**. 공유된 큐를 찾아 AirPrint용 DNS-SD 레코드(`_ipp._tcp`, `_ipps._tcp`, `_universal` 서브타입)로 광고하고, IPP와 CUPS 웹 화면(관리 화면 포함)을 중계한다. |

망 B에서 보면 `https://<LXC 이름>.local:631/` 이 곧 SBC의 CUPS다. 경로도 같고
(`/printers/EPSON_L3206`, `/admin`, `/jobs`), 프린터 추가·삭제, 작업 취소, 설정 변경이 모두 된다.
CUPS에 큐를 추가하고 공유하면 30초 안에 망 B에도 나타난다.

printbridge는 프린터 언어를 전혀 모른다. 업스트림이 IPP를 말하기만 하면 되므로
`ipp-usb`가 노출하는 드라이버리스 프린터도 `printers = ["ipp/print"]`로 지정하면 된다.

## 설치

기본 브랜치에 푸시할 때마다 GitHub Actions가 `amd64`, `arm64`, `armv7`, `armv6`용 바이너리를 빌드해
**latest** 릴리스에 올린다. 장비에서는 `install.sh`로 설치하며, 다시 실행하면 업데이트된다(설정은 유지).

저장소가 비공개이므로 이 저장소를 읽을 수 있는 GitHub 토큰이 필요하다
(Fine-grained token, 이 저장소에 *Contents: Read-only*).

```sh
export GITHUB_TOKEN=github_pat_...
curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" -H "Accept: application/vnd.github.raw" \
  https://api.github.com/repos/StaticDoDoubleG/PrintBridge/contents/install.sh -o install.sh

sudo -E sh install.sh sbc --allow 10.8.0.0/24   # 프린터가 연결된 SBC
sudo -E sh install.sh relay                      # 원격 망의 LXC/VM
```

`sbc`는 CUPS·드라이버·SANE을 설치하고 `deploy/sbc-setup.sh`로 프린터 큐를 만든다(뒤의 옵션이 그대로 전달된다).
처음 설치하면 `/etc/printbridge/config.toml`에 예시 설정이 깔리므로 주소와 인터페이스를 고친 뒤
`printbridge -config /etc/printbridge/config.toml -probe`로 확인하고 `systemctl start printbridge`로 시작한다.
배포 파일은 `/usr/share/printbridge/`에 함께 설치된다.

## 1. SBC (CUPS) 설정

드라이버는 PrintBridge에 들어 있지 않다. 프린터별 드라이버는 SBC의 CUPS에만 설치하며,
업데이트도 SBC에서 `apt upgrade`로 한다. 릴레이(망 B)는 드라이버가 바뀌어도 손댈 것이 없다.

USB 프린터를 연결한 뒤 스크립트를 실행하면 프린터를 찾아 드라이버를 고르고 공유 큐를 만든다.

```sh
sudo deploy/sbc-setup.sh --dry-run          # 무엇을 할지만 출력
sudo deploy/sbc-setup.sh --name EPSON_L3206
```

**Epson L3206**: 범용 Epson 드라이버(`printer-driver-escpr`, 1.7.17과 1.8.8 확인)의 모델 목록에
L3200/L3210 시리즈가 없다. 스크립트는 이 경우 같은 본체의 Wi-Fi 모델인 **L3250 시리즈** 항목을
대신 쓴다. 다른 항목을 쓰려면 `--ppd "L3110 Series"`처럼 지정한다. 새 프린터가 목록에 없으면
스크립트의 `fallback()`에 한 줄을 추가하면 된다.

이미 잘 인쇄되는 큐가 있다면 다시 만들 필요 없이 공유만 켜면 된다.

```sh
sudo cupsctl --share-printers --remote-admin
sudo lpadmin -p <큐 이름> -o printer-is-shared=true
```

### 접근 권한

기본은 **모든 작업을 로그인 없이** 쓰는 것이다. 관리 작업에만 로그인을 요구하려면 관제 화면의
Administration 맨 아래 **관리 잠금** 토글을 켠다.

| | 잠금 꺼짐 (기본) | 잠금 켜짐 |
|---|---|---|
| 인쇄, 스캔, 목록 보기 | 로그인 없음 | 로그인 없음 |
| 프린터 일시정지·재개, 작업 취소, 테스트 페이지 | 로그인 없음 | 로그인 없음 |
| 프린터 추가·삭제·수정, 서버 설정 변경, 로그 보기 | 로그인 없음 | 로그인 필요 |
| 잠금 토글 자체 | 누구나 켤 수 있음 | 끄려면 로그인 필요 |

로그인 계정은 SBC의 리눅스 계정 중 `lpadmin` 그룹에 속한 사용자다(`sudo usermod -aG lpadmin <계정>`).
별도의 관제 화면 비밀번호는 없다.

SBC에서 처음 한 번 CUPS를 열어 준다. `sbc-setup.sh`가 `printbridge`가 설치되어 있으면 함께 해 준다.

```sh
sudo deploy/sbc-setup.sh --allow 10.8.0.0/24            # VPN 대역 허용 + 로그인 없이
# 또는 직접:
sudo printbridge cups-access -allow @LOCAL,10.8.0.0/24 open   # lock / status 도 있음
sudo systemctl restart cups
```

`-allow`는 `cupsd.conf`의 `<Location />`, `/admin` 등에 `Allow` 줄을 넣는다. 망 B의 요청은 모두 릴레이의
VPN 주소에서 온 것으로 보이므로 VPN 대역을 넣어야 한다. `Port 631`(모든 인터페이스 수신)은 `cupsctl --share-printers`가 설정한다.
원래 `cupsd.conf`는 `cupsd.conf.orig`로 남는다.

CUPS 관리 화면의 Server Settings("Change Settings")는 `cupsd.conf`의 접근 규칙을 CUPS 방식으로 다시 쓰므로,
그 뒤에 로그인을 요구하기 시작하면 `printbridge cups-access open`을 다시 실행한다.

잠금이 꺼진 동안에는 관제 화면에 닿는 누구나 프린터를 지우거나 서버 설정 파일을 고칠 수 있다.
다른 사람의 인쇄 문서 내려받기(CUPS-Get-Document)는 어느 쪽에서도 건드리지 않고 CUPS 기본값대로 둔다.

## 2. 원격 망의 LXC/VM (printbridge)

- 망 B의 LAN에 **브리지된** 인터페이스가 있어야 한다(멀티캐스트가 나가야 함).
- VPN으로 SBC의 631 포트에 닿아야 한다. LXC 안에서 WireGuard를 쓰려면 호스트에
  wireguard 모듈이 있어야 하고, 비특권 컨테이너면 `/dev/net/tun` 전달이 필요할 수 있다.

```sh
go build -o printbridge ./cmd/printbridge
sudo install -m755 printbridge /usr/local/bin/
sudo install -Dm644 deploy/config.example.toml /etc/printbridge/config.toml   # 수정할 것 (SBC는 config.sbc.example.toml)
sudo install -m644 deploy/printbridge.service /etc/systemd/system/

# 업스트림 연결, 발견된 큐, 광고될 TXT 레코드를 미리 확인
printbridge -config /etc/printbridge/config.toml -probe

sudo systemctl enable --now printbridge
```

`-probe` 출력의 `pdl=`에 `image/urf` 또는 `application/pdf`가, 그리고 `URF=`가 있어야
Apple 기기에서 인쇄할 수 있다. 없으면 SBC에 `cups-filters`가 빠진 것이다.

다른 아키텍처는 `GOOS=linux GOARCH=arm64 go build ...`.

## 3. 스캔

복합기의 스캐너도 관제 화면에서 쓸 수 있다. 화면 상단의 **Scan** 메뉴에서 스캐너·색상·해상도·
용지 크기·파일 형식(PDF/JPEG/PNG)을 고르고 스캔하면, 결과가 목록에 쌓이고 내려받거나 지울 수 있다.

```
 브라우저 ──▶ 릴레이(망 B) /scan/ ──VPN──▶ SBC의 스캔 서비스 ──▶ scanimage(SANE) ──USB──▶ 스캐너
```

- 스캔 서비스는 스캐너가 물린 **SBC에서** 돈다. 같은 `printbridge` 바이너리에 설정의 `[scan]`만 넣으면 된다
  (`deploy/config.sbc.example.toml`).
- 릴레이는 `scan_url`이 지정되면 `/scan/`을 그 서비스로 넘기고 CUPS 화면에 Scan 메뉴를 추가한다.
- 망 A에서도 같은 화면을 쓰려면 SBC에서 로컬 CUPS를 `advertise = false`로 비추면 된다(예시 설정 참고).

SBC 준비:

```sh
sudo apt install sane-utils
scanimage -L        # 스캐너가 보이는지 확인. 여기서 안 보이면 PrintBridge에서도 안 보인다.
```

스캐너 드라이버(SANE 백엔드)도 프린터 드라이버처럼 SBC 쪽 몫이다. `scanimage -L`에 아무것도 안 나오면
해당 모델을 지원하는 백엔드(예: Epson의 `epsonscan2`)를 설치해야 한다. systemd로 띄울 때는 스캐너 접근용
드롭인(`deploy/printbridge-scan.conf`)을 SBC에만 설치한다.

제약:

- 한 번에 한 장, 파일 하나다. 여러 장을 하나의 PDF로 묶는 기능은 아직 없다.
- 스캔 파일은 지울 때까지 SBC에 남고, 관제 화면에 접근할 수 있는 사람은 누구나 모든 파일을 보고 지울 수 있다.
- 스캔 서비스 자체에는 인증이 없다. `listen`은 VPN 주소나 루프백으로만 둔다.

## 동작 방식

- **주소 재작성**: 경로는 그대로 두고 호스트만 바꾼다.
  `ipp://relay.local:631/printers/X` ↔ `ipp://10.8.0.1:631/printers/X`.
  IPP 메시지 본문의 `uri` 값, HTTP `Location`, HTML 안의 절대 링크, `Origin`/`Referer`에 적용한다.
  인쇄 문서 데이터는 건드리지 않고 스트리밍한다.
- **큐 발견**: 30초마다 CUPS에 공유 큐 목록과 각 큐의 속성을 묻고, 광고를 그에 맞춘다.
  3회 연속 실패하면 광고를 내리고(goodbye), 복구되면 다시 올린다.
- **TLS**: CUPS처럼 한 포트에서 평문과 TLS를 모두 받는다(첫 바이트로 구분).
  브라우저가 평문으로 오면 https로 넘긴다. 자체 서명 인증서라 처음에 경고가 한 번 뜬다.
- **테마**: CUPS 웹 화면이 불러오는 `/cups.css` 하나만 내장 스타일시트
  (`internal/bridge/theme/cups.css`)로 바꿔 내려주고, 좌상단 이름을 PrintBridge로 바꾼다.
  그 밖의 페이지 내용과 동작은 그대로다. 기기의 밝은/어두운 모드를 따르며, `theme = false`로 끌 수 있다.
  글꼴(Google Sans Flex, Noto Sans KR — 둘 다 SIL OFL 1.1, 라이선스는 `theme/fonts/` 아래)은
  바이너리에 내장되어 `/.printbridge/fonts/`에서 제공되므로 인터넷 연결이 필요 없다.
- **프린터 웹 페이지 링크**: TXT의 `adminurl`이 릴레이 주소를 가리키므로 macOS의
  "프린터 웹 페이지 보기"가 망 B에서 바로 열린다.

## 한계

- 접근 제어는 CUPS에 맡긴다. 릴레이는 아무것도 막지 않으며, 보호 수준은 위의 관리 잠금이 전부다.
- CUPS 입장에서는 망 B의 모든 사용자가 릴레이의 VPN 주소 하나로 보인다.
- 릴레이→업스트림 구간은 TLS 인증서를 검증하지 않는다(CUPS가 자체 서명). VPN이나 루프백을 전제로 한다.
- 인쇄할 기기가 원격 LAN이 아니라 **VPN에 직접 붙은 피어**(예: 외부의 iPhone)라면 mDNS가
  닿지 않으므로 자동 탐색이 안 된다. 그 경우는 유니캐스트 DNS-SD가 필요하며 아직 구현되지 않았다.

## 개발

```sh
go test ./...
```
