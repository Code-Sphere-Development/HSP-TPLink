# HSP-TPLink

TP-Link-Plugin für HomeSphere: steuert **Kasa**- und **Tapo**-Geräte lokal im Heimnetz, ohne TP-Link-Cloud. Plugin-ID: `tplink`.

## Unterstützte Geräte

| Familie | Beispiele | Protokoll |
|---|---|---|
| Kasa Steckdosen (auch mit Energiemessung) | HS100, HS110, KP115, KP125 | Kasa-Altprotokoll (TCP/UDP 9999); neuere Firmware: Kasa-Protokoll über KLAP |
| Kasa Steckdosenleisten | HS300, KP303, KP400 | Altprotokoll, **jede Steckdose ein eigenes Gerät** |
| Kasa Schalter und Dimmer | HS200, HS210, HS220 | Altprotokoll; ein Dimmer erscheint als Licht mit Helligkeit |
| Kasa Lampen und Lichtbänder | KL110, KL120, KL125, KL130, KL430, LB1xx | Altprotokoll: Helligkeit, Farbtemperatur, Farbe (Farbton/Sättigung) |
| Tapo Steckdosen | P100, P105, P110, P115 | KLAP |
| Tapo Steckdosenleisten | P300, P304M | KLAP, jede Steckdose ein eigenes Gerät |
| Tapo Schalter und Lampen, Lichtbänder | S500, S505D, L510, L530, L900, L920, L930 | KLAP |

Nicht unterstützt: Tapo-Kameras, Hubs und deren Sensoren, Staubsauger, Geräte mit der älteren Tapo-Anmeldung („securePassthrough“, RSA+AES) und
Geräte mit HTTPS-Transport (`AES` über TLS). Solche Geräte werden bei der Suche erkannt, mit einer Warnung im Log übersprungen und nie
angesprochen. Ältere Tapo-Firmware (vor etwa 2022) gehört dazu: ein Firmware-Update bringt meist KLAP.

## Was in HomeSphere erscheint

Je **physischem Gerät** ein Gerät (stabile ID: MAC-Adresse). Nur, was das Gerät meldet, wird angelegt.

| Fähigkeit | Typ | Hinweis |
|---|---|---|
| Steckdose / Schalter | `switch` | ein/aus; bei Steckdosen als „outlet“ dargestellt |
| Licht | `light` | an/aus, Helligkeit; Farbtemperatur mit dem Kelvin-Bereich des Geräts; Farbe (`#rrggbb`, nur Farbton und Sättigung, die Helligkeit ist getrennt) |
| Leistung (W), Spannung (V), Strom (A) | `sensor` | nur Kasa-Steckdosen mit Messung; Tapo meldet nur die Leistung |
| Energie gesamt (kWh) | `sensor`, `state_class: total_increasing` | nur Kasa |
| Energie heute (kWh), Energie Monat (kWh) | `sensor`, `total_increasing` | Kasa: heute; Tapo: heute und Monat |
| WLAN-Signal (dBm), Firmware | `sensor`, **Diagnose** | standardmäßig deaktiviert |
| Status-LED | `switch`, **Diagnose** | nur Kasa-Altprotokoll (`led_off`) |

**Steckdosenleisten:** Jede Steckdose ist ein eigenes Gerät (Name = Alias aus der Kasa-/Tapo-App, ID `<MAC der Leiste>-<Nr.>`), denn sie
haben eigene Namen, eigene Messwerte und stehen in verschiedenen Räumen. Die Leiste selbst bleibt als Gerät mit den Diagnosewerten
(Signal, Firmware, Status-LED). Die Steckdosen tragen nicht die MAC der Leiste, damit der Kern sie nicht mit ihr zusammenführt.

Geräte, die nicht mehr antworten, bleiben in HomeSphere erhalten und stehen auf „nicht verfügbar“ (Grund `no_response`); das Plugin löscht
nie ein Gerät. Pro Wechsel (erreichbar ↔ nicht erreichbar) steht genau eine Zeile im Log.

## Installation

In HomeSphere unter **Verwaltung → Erweiterungen → Plugins → Von GitHub installieren** die Repo-URL
`https://github.com/Code-Sphere-Development/HSP-TPLink` eintragen. HomeSphere lädt das Paket des neuesten Releases für die eigene Plattform
(linux/amd64, linux/arm64 oder darwin/arm64 für die Entwicklung auf dem Mac), installiert es deaktiviert und sucht danach alle 6 Stunden
nach neuen Releases. Die Pakete sind nicht signiert: nur aus diesem Repo installieren.

## Einstellungen

| Einstellung | Bedeutung | Standard |
|---|---|---|
| `username` | E-Mail-Adresse des TP-Link-Kontos (nötig für Tapo und neuere Kasa-Geräte) | leer |
| `password` | Passwort des TP-Link-Kontos (der Kern versiegelt es) | leer |
| `discovery` | Geräte per UDP-Broadcast suchen, beim Start und alle 10 Minuten | an |
| `hosts` | Liste fester Adressen (IP oder Hostname, ohne Schema und Port) für Geräte, die die Suche nicht erreicht | leer |
| `broadcast` | Broadcast-Adresse der Suche (IPv4) | `255.255.255.255` |
| `poll_seconds` | Abfrageintervall, 5–3600 | 15 |

Benutzername und Passwort gehören zusammen: beide oder keines. Wer nur Kasa-Geräte mit dem Altprotokoll hat, braucht keines von beidem.

### Tapo und das TP-Link-Konto

Tapo-Geräte (und neuere Kasa-Firmware) melden sich lokal über **KLAP** an: Beide Seiten beweisen, dass sie den Hash aus E-Mail-Adresse und
Passwort **desselben TP-Link-Kontos** kennen, mit dem das Gerät in der App eingerichtet wurde. Das Plugin berechnet diesen Hash lokal und
schickt ihn nur an das Gerät im Heimnetz. Es spricht **nie mit der TP-Link-Cloud**; Benutzername, Passwort und Hash stehen in keinem Log,
keinem Fehlertext und keinem Wert. Die E-Mail-Adresse muss genau so geschrieben sein wie in der App (inklusive Groß-/Kleinschreibung).
Stimmen die Zugangsdaten nicht, steht „the device does not accept the TP-Link account“ im Log.

### Docker

Die Suche per UDP-Broadcast erreicht Geräte nur, wenn der Container im Netzwerk des Heims sitzt: **Host-Networking** (`network_mode: host`)
verwenden. Ohne Host-Networking (Bridge-Netz, Swarm) die Geräte unter `hosts` eintragen und `discovery` ausschalten. Hat der Rechner mehrere
Netzwerkkarten, geht der Broadcast `255.255.255.255` nur über eine davon: dann in `broadcast` die Broadcast-Adresse des Heimnetzes eintragen
(z. B. `192.168.1.255`) oder die Geräte unter `hosts` nennen. Die Geräte hören auf TCP 9999 (Kasa-Altprotokoll) und TCP 80 (KLAP).

## Wie das Plugin arbeitet

- **Suche:** UDP 9999 (Kasa, verschleiertes `get_sysinfo`) und UDP 20002 (Tapo und neuere Kasa-Firmware). Eine Adresse, die beide beantwortet,
  wird als neueres Gerät geführt. Wechselt ein Gerät die IP-Adresse, übernimmt die neue Adresse das Gerät; die alte wird vergessen.
- **Feste Adressen** werden der Reihe nach probiert: Kasa-Altprotokoll, Tapo über KLAP, Kasa über KLAP.
- **Abfrage:** alle `poll_seconds`, höchstens 8 Geräte gleichzeitig. Jeder Netzwerkzugriff hat eine Zeitgrenze (8 s je Zugriff, 15 s je Gerät).
  Antwortet ein Gerät nicht, wird die Abfrage mit wachsendem Abstand (bis 5 Minuten) wiederholt. Nach einem Befehl liest das Plugin den
  Zustand sofort neu, damit der Kern ihn bestätigen kann.
- **KLAP-Sitzungen** werden je Gerät wiederverwendet. Läuft eine Sitzung ab oder lehnt das Gerät sie ab (z. B. nach einem Neustart), meldet
  sich das Plugin neu an und wiederholt die Anfrage einmal.
- **Farbe:** Geräte speichern Farbton und Sättigung als ganze Zahlen. Damit der Kern einen Befehl bestätigen kann, meldet das Plugin die
  zuletzt gewählte Farbe zurück, solange das Gerät diese Werte zeigt.

## Grenzen

- **Tapo meldet keinen Gesamtverbrauch** (`get_energy_usage` kennt nur Leistung, Tag und Monat) und keine Spannung oder Stromstärke;
  der Zähler „Energie gesamt“ gibt es nur bei Kasa.
- Die Tapo-Steckdosen einer Leiste haben nur den Schalter, keine Messwerte je Steckdose.
- Die Status-LED ist nur beim Kasa-Altprotokoll schaltbar.
- Der Farbtemperatur-Bereich einer Kasa-Lampe ist nach Modell hinterlegt (KL130, LB130, KL430, KL420, KL400: 2500–9000 K; KL125: 2500–6500 K;
  übrige 2700–6500 K), weil das Gerät ihn nicht meldet. Tapo-Lampen melden ihren Bereich selbst.
- Lichteffekte und Szenen (Kasa-Lichtbänder, Tapo L9xx) werden nicht angeboten.
- Die Firmware-Version steht als Diagnosewert, nicht als Gerätefeld.
- Das Plugin legt keine Aktionen und keine Seiten an: alles läuft über Einstellungen, Geräte und Dashboards.

## Was geprüft ist und was nicht

Die Protokolle sind aus den öffentlichen Beschreibungen (u. a. dem Projekt python-kasa, nur gelesen, nichts übernommen) in eigenem Go-Code
umgesetzt. **Gegen echte Geräte wurde bisher nichts geprüft**; die Tests laufen gegen Fakes auf Loopback, die nach derselben Beschreibung
geschrieben sind. Von einem echten Test noch offen sind insbesondere:

- die Hash-Formeln von KLAP v1 und v2 und die Schlüsselableitung (nur Selbstkonsistenz belegt),
- die Felder der Tapo-Antworten (`color_temp_range`, `get_child_device_list`, `control_child`, `get_energy_usage` in mW/Wh),
- die Form der Suchanfrage auf UDP 20002 (Kopf, CRC, RSA-Schlüssel); zu Meldungen unerwünschter Antworten bitte das Log beilegen,
- Kasa-Altprotokoll: verifiziert ist nur die Verschleierung (bekannter Testvektor); Felder wie `children[].id` als Kontext für Steckdosenleisten
  stammen aus der Beschreibung.

## Entwicklung

```bash
make test                                   # go test ./...
make check SMARTHOME=/pfad/zu/smarthome     # baut und lässt den Kern das Paket prüfen (market pack)
make package SMARTHOME=/pfad/zu/smarthome   # dist/tplink-<version>-<os>-<arch>.tar.gz
```

Lokal baut das Plugin gegen das SDK in einem Checkout von HomeSphere. Dafür eine `go.work` anlegen (sie ist nicht im Repo):

```
go 1.27

use .

replace github.com/Code-Sphere-Development/HomeSphere/sdk/go => /pfad/zu/HomeSphere/sdk/go
```

Die Tests laufen gegen Fakes auf Loopback (verschleierter TCP-Server, UDP-Responder, ein HTTP-Gerät mit der Geräteseite von KLAP), nie gegen
echte Geräte oder die TP-Link-Cloud.

## Release

1. Version in `plugin/plugin.yaml` erhöhen und committen.
2. Tag `v<version>` setzen und pushen (`git tag v0.1.0 && git push origin v0.1.0`).
3. Der Workflow `.github/workflows/release.yml` prüft, dass der Tag zur Version passt, baut den Kern (für `market pack`) aus dem
   öffentlichen HomeSphere-Repo, testet, paketiert für linux/amd64, linux/arm64 und darwin/arm64 und legt das GitHub-Release mit den
   Paketen an. Der Release baut gegen das SDK auf `main` von HomeSphere, nicht gegen den in `go.mod` festgehaltenen Stand.
4. HomeSphere erkennt das neue Release beim nächsten Abgleich; aktualisiert wird auf Klick.

## Logo

Das Logo (`plugin/ui/logo.svg`) stammt von [Simple Icons](https://simpleicons.org) (CC0). Die Marke gehört ihrem jeweiligen Inhaber; die Nutzung des Logos bedeutet keine Verbindung zum Inhaber.
