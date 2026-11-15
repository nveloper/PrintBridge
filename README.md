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
| printbridge (망 B) | CUPS 큐의 속성을 읽어 AirPrint용 DNS-SD 레코드(`_ipp._tcp`, `_ipps._tcp`, `_universal` 서브타입)를 만들어 광고하고, IPP 요청/응답 안의 URI를 재작성하며 중계한다. |

printbridge는 프린터 언어를 전혀 모른다. 업스트림이 IPP를 말하기만 하면 되므로
CUPS 큐든, `ipp-usb`가 노출하는 드라이버리스 프린터든 `[[printer]]`만 추가하면 된다.

## 1. SBC (CUPS) 설정

기존 CUPS 구성에 다음만 확인한다.

```sh
# 프린터 공유 + 망 A용 AirPrint 광고
sudo apt install cups cups-filters avahi-daemon printer-driver-escpr
sudo cupsctl --share-printers
sudo lpadmin -p EPSON_L3206 -o printer-is-shared=true
```

`/etc/cups/cupsd.conf` 에서 VPN 인터페이스로도 수신하고, 릴레이의 VPN 주소를 허용한다.

```
Port 631
<Location />
  Order allow,deny
  Allow @LOCAL
  Allow 10.8.0.0/24      # VPN 대역
</Location>
```

## 2. 원격 망의 LXC/VM (printbridge)

- 망 B의 LAN에 **브리지된** 인터페이스가 있어야 한다(멀티캐스트가 나가야 함).
- VPN으로 SBC의 631 포트에 닿아야 한다. LXC 안에서 WireGuard를 쓰려면 호스트에
  wireguard 모듈이 있어야 하고, 비특권 컨테이너면 `/dev/net/tun` 전달이 필요할 수 있다.

```sh
go build -o printbridge ./cmd/printbridge
sudo install -m755 printbridge /usr/local/bin/
sudo install -Dm644 deploy/config.example.toml /etc/printbridge/config.toml   # 수정할 것
sudo install -m644 deploy/printbridge.service /etc/systemd/system/

# 업스트림 연결과 광고될 TXT 레코드를 미리 확인
printbridge -config /etc/printbridge/config.toml -probe

sudo systemctl enable --now printbridge
```

`-probe` 출력에 `pdl=`에 `image/urf` 또는 `application/pdf`가, 그리고 `URF=`가 있어야
Apple 기기에서 인쇄할 수 있다. 없으면 SBC에 `cups-filters`가 빠진 것이다.

다른 아키텍처(예: SBC에서 직접 돌릴 때)는 `GOOS=linux GOARCH=arm64 go build ...`.

## 동작 방식

- **경로 매핑**: 업스트림 전체를 `/<id>/` 아래에 둔다.
  `ipp://relay:631/l3206/printers/EPSON_L3206` ↔ `ipp://10.8.0.1:631/printers/EPSON_L3206`,
  작업 URI(`/jobs/N`)도 같은 규칙.
- **URI 재작성**: IPP 메시지 본문의 `uri` 값(printer-uri, job-uri, printer-icons …)을 양방향으로
  바꾼다. 문서 데이터는 건드리지 않고 스트리밍한다.
- **광고 수명**: 30초마다 업스트림을 조회한다. 3회 연속 실패하면 광고를 내리고(goodbye),
  복구되면 다시 올린다. VPN이 끊긴 동안 기기에 죽은 프린터가 보이지 않는다.
- **TLS**: CUPS처럼 한 포트에서 평문과 TLS를 모두 받는다(첫 바이트로 구분).
- **차단**: CUPS 관리 연산(IPP 0x4000 이상)과 웹 인터페이스는 중계하지 않는다.
  GET은 아이콘·ICC 등 정적 리소스만 통과한다.

## 한계

- 릴레이→업스트림 구간은 TLS 인증서를 검증하지 않는다(CUPS가 자체 서명). VPN이나 루프백을 전제로 한다.
- 접근 제어는 없다. 광고가 닿는 망의 누구나 인쇄할 수 있다(일반 AirPrint 프린터와 동일).
- 인쇄할 기기가 원격 LAN이 아니라 **VPN에 직접 붙은 피어**(예: 외부의 iPhone)라면 mDNS가
  닿지 않으므로 이 릴레이로는 자동 탐색이 안 된다. 그 경우는 유니캐스트 DNS-SD가 필요하며 아직 구현되지 않았다.

## 개발

```sh
go test ./...
```
