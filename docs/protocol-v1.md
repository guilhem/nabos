# NabOS runtime architecture

NabOS runs three processes on the system D-Bus. Local application and hardware
traffic uses typed D-Bus; no MQTT broker is installed on the device.

| Process | Responsibility | Contract |
|---|---|---|
| `nab-hardware` (Rust, `core/`) | Ears, LEDs, physical button, RFID/NFC; low-level driver timing and physical presence | [NabHardware1](hardware-dbus.md), root `/io/github/guilhem/NabHardware1` |
| `nabos` (Go, `services/cmd/nabos`) | State machine, media queue, choreography, application scheduling, HTTP administration and Home Assistant | Direct clients of hardware and device-core |
| `device-core` (independently pinned Rust source) | NetworkManager, audio through PipeWire, Linux configuration, clock, SSH, voice and RAUC updates | `io.github.guilhem.DeviceCore1`, root `/io/github/guilhem/DeviceCore1`; [network contract](network-dbus.md) |

Go owns playback and choreography sequencing. Device-core plays audio and
reports progress over D-Bus; Go sends typed LED and ear operations to hardware.
Rust owns driver timing and calibration, without application states or media.
Home Assistant connects to its separately configured MQTT broker. MQTT tooling
on build/test hosts serves only Home Assistant fixtures.

## Units and permissions

`nab-hardware.service` is `Type=notify`, with `NotifyAccess=main` and a one-second
systemd watchdog. It exports `io.github.guilhem.NabHardware1` on D-Bus.
Calibration starts only after systemd acknowledges readiness; the D-Bus `Ready`
property remains false while required hardware is initializing. Worker health
gates watchdog notifications, and `ExecStopPost` invokes
`/usr/bin/nab-hardware --stop-hardware` after process exit. The helper requests
motor outputs low first, then clears all five LEDs and waits for the controller
sync. Both stops are attempted; either error produces a nonzero exit status.
See [ear lifecycle and supervision](hardware-dbus.md#ear-lifecycle-and-supervision)
for recovery behavior and qualification limits.

Hardware has only the supplementary `gpio` group and no capabilities.
Ears use `gpiocdev` directly through `/dev/gpiochip*`, without `/dev/ear*` devices
or an ear kernel module. LEDs use the five Linux multicolor devices at
`/sys/class/leds/multi:indicator-0` through `multi:indicator-4`, with sysfs write
access confined to hardware. No userspace LED DMA or `/dev/mem` access is needed.
The image must expose writable LED attributes inside the confined service.
udev assigns only `/dev/i2c-1` to the dedicated `nab-hardware` group with mode
`0660`; other service accounts have no membership in that group. `i2c-dev` loads
through `modules-load.d`, and the slot's Linux DTB enables bus 1. The udev
`systemd` tag exposes `dev-i2c\x2d1.device`; hardware requires and starts after
that device unit, once udev has applied its permissions. Bus 1 remains required
for the audio codec even when no tag reader is present. Hardware probes
the reader at address `0x50` and uses the external Rust `cr14` or `st25r391x`
crate directly over I²C. Their Git revisions are pinned in `core/Cargo.toml` and
`core/Cargo.lock` and included in Cargo vendor inputs. There are no CR14 or
ST25R391x kernel modules, reader overlays, `/dev/rfid0` or `/dev/nfc0`, or separate
reader probe unit.

`nabos.service` receives only `CAP_NET_BIND_SERVICE` for HTTP `:80`.
`PrivateDevices=yes` hides physical devices. Its data is `/data/nabos` and its
volatile working directory is `/run/nabos` (`RuntimeDirectory=nabos`).
Hardware works in `/run/nab-hardware` and has no application data write exception.
The application runs as `nab-app`, hardware as `nab-hardware`, and system
services as `device-core`. These locked accounts have no login shell.
`nabos` is reserved for SSH administration. `NoNewPrivileges=yes` and
`ProtectSystem=strict` remain enabled, and device-core has no capabilities.

D-Bus policies reserve each service name to its dedicated account. Clients
authenticate the bus-supplied Unix UID and pin the connection's unique name,
including across asynchronous replies. ProcessFD and systemd unit lookups are
not required. Device-core accepts physical presence only from `nab-hardware`
and maintenance agents from `nab-app:nab-hardware`, in that order. Both agents
must quiesce before maintenance. After acknowledging release, Go waits for
`Manager.Maintenance=false` before resuming application work.

PipeWire, WirePlumber and LVA use the separate `nab-audio` account and session
`user@1004`. Device-core connects through the group-restricted native socket
`/run/nabos-audio/pipewire-0`; it can read application media through `nab-media`
without accessing application settings.

The root remains read-only. Linux settings stay in
`/data/device-core/settings.json`; application settings, administration,
schedules, tags and media stay under `/data/nabos` (`application.json`).
Settings writes are atomic and mode 0600. Uploaded sounds use mode 0640 so
device-core can read them through `nab-media`; boot also updates existing sounds.
The operator home and LVA files
remain under `/var/lib/nabos`, bound from `/data/system` by the NixOS initrd.
There is no migration of the former MQTT protocol, API names or settings.

## Configuration

| Application variable | Default |
|---|---|
| `NABOS_HTTP_ADDR` | `:8080` locally, `:80` in the image |
| `NABOS_DATA_DIR` | `/data/nabos` |
| `NABOS_SOUNDS_DIRS` | `/data/nabos/media/managed-sounds:/data/nabos/media/sounds`. The Zero 2 W image also searches `/run/nabos-speech`. |
| `NABOS_CHOREOGRAPHIES_DIRS` | `/usr/share/nabos/choreographies:/data/nabos/media/choreographies` |
| `NABOS_PIPER` | Absolute path to the Piper executable on the Zero 2 W image |
| `NABOS_SPEECH_DIR` | `/run/nabos-speech` on the Zero 2 W image |
| `NABOS_VERSION` | Build/release version |
| `NABOS_WEATHER_URL` / `NABOS_GEOCODING_URL` | Open-Meteo endpoints |
| `NABOS_DEVICE_BUS_ADDRESS` | System bus in production; explicit private bus for tests |

An explicit address applies to hardware and every Go device-core connection,
including the dedicated audio owner, settings and maintenance. Connection
failure never falls back to the system bus.

In **Settings**, install the French Nabaztag voice on demand. NabOS fetches the
pinned OCI artifact from `ghcr.io/guilhem/nabos-voices` and installs its Piper
model and configuration together in `$NABOS_DATA_DIR/voices/fr_FR-nabaztag/v1/`.
The installation survives RAUC updates. It requires persistent storage and an
Internet connection for the download. The installed files can be used offline.
The first voice was fine-tuned from the [Piper SIWIS medium checkpoint](https://huggingface.co/datasets/rhasspy/piper-checkpoints/tree/75145195cb7fcfbc5b4daf5b32cc3f9a80a09f5b/fr/fr_FR/siwis/medium)
using the NabOS French surprise and magic 8-ball recordings credited in
[NOTICE](../NOTICE).

On the Raspberry Pi Zero 2 W, install the voice, then enter a short phrase
under **Réglages → Voix française du Nabaztag** and select **Faire parler
le lapin**. Piper synthesizes it locally and NabOS plays it on the rabbit's
speaker. Each preview loads the model before synthesizing. The model is
downloaded on demand and lives on the data partition across image updates.

To link the owner's ChatGPT account, open **Réglages → Compte ChatGPT** in
the rabbit's HTTPS administration interface. On the stock image this requires
a trusted reverse proxy that forwards the original HTTPS scheme.

1. Select **Connecter mon compte ChatGPT** and open the OpenAI link in a new tab.
2. Authorize NabOS to use your ChatGPT plan. When the browser navigates to
   `http://127.0.0.1:<port>/auth/callback`, copy the entire address from the
   address bar. A connection error is expected on a phone.
3. Return to the original settings tab, paste the address into **Adresse de
   retour** and select **Terminer la connexion**. The linked account appears in
   the same section. If the attempt expires, restart it in that tab.

The pasted address contains a one-time authorization code. Only paste it into
the rabbit's authenticated settings. NabOS checks the pending sign-in and
exchanges the code directly with OpenAI. If the account is registered and plan
access is missing, select **Autoriser l’utilisation de mon forfait ChatGPT**.
If you cancelled before registration, start a new connection. Use
**Déconnecter le compte ChatGPT** to sign out. Credentials are stored in
`$NABOS_DATA_DIR/chatgpt/account.json`, readable only by the service user.
Copying the loopback address is a NabOS adaptation of the desktop
[Sign in with ChatGPT protocol](https://developers.openai.com/siwc/token-sharing-open-source/sign-in).

Hardware retains `NABOS_GPIO_CHIP` (`/dev/gpiochip0`), `NABOS_BUTTON_GPIO` (`17`)
and `NABOS_LED_BRIGHTNESS` (`200`). `NABOS_LED_SYSFS` (`/sys/class/leds`) selects
the LED class root, including temporary fixtures. The driver validates each
`max_brightness` as 255 and maps RGB through its `multi_index`; wire GRB encoding
belongs to the kernel driver. The overlay declares RGB components and labels,
without selectable wire order. `NABOS_WS2811_LIB` and `NABOS_LED_STRIP`
are removed. `NABOS_LOG=debug` enables detailed logs.

LED Set/Pulse replies report asynchronous sysfs acceptance, with no atomic
physical frame guarantee. Initialization and Clear write brightness zero to all
five LEDs, then write `1\n` to the first LED's controller-wide `sync` attribute.
The kernel waits for queued work and retransmits the complete desired frame,
with a 100 ms bound per transfer and error propagation. Maintenance stays
blocked after a failed Clear. Sync completion reports kernel completion,
and requires separate electrical qualification. See
[LED completion and shutdown](hardware-dbus.md#led-completion-and-shutdown).
Device-core's source pin and settings contract are independent of NabOS's
revision. Its image environment and access policy are described in the
[build guide](build.md).

### Reverse proxies

NabOS can serve its interface at a proxy's site root or beneath a path such as
`/nabaztag`, without response rewriting. Home Assistant ingress is one supported
use of this general proxy configuration.
Administration still requires the rabbit's password and a session. All writes
still require an Origin (or a Referer when Origin is absent) matching the public
scheme and Host. Direct access continues to work.

Trust is disabled by default. For initial setup, open the rabbit's local IP
directly in your browser, sign in and open **Réglages → Accès via un proxy**.
Enter the trusted proxy IP address(es) or CIDRs separated by commas, for example
`192.168.20.144`, and select **Enregistrer l’accès via le proxy**. Use the IP
that actually connects to the rabbit; a container, NAT or another proxy can
change that address. Prefer one exact IP rather than a LAN subnet; include only
proxies whose headers you control. Loopback and private networks are not
implicitly trusted. Matching uses the actual TCP peer, never `X-Forwarded-For`.

Saving applies immediately without a restart. Empty the field and save to
disable trust. The confirmation renders directly, without redirecting through a
proxy that may just have been removed. If proxy access stops working, reopen the
rabbit's local IP directly to repair the configuration.

NabOS stores only this HTTP policy in `/data/nabos/trusted-proxies`, a separate
application-owned file with mode `0600`, using atomic replacement. It does not
change `application.json` or the device-core settings schema, so an older RAUC
slot can still read the application settings. A missing file disables trust;
an unreadable or invalid file also disables trust and reports the error in local
Settings and the log, without resetting other settings or the admin password.
Invalid form values cannot replace the active policy. Failed writes keep the
previous policy unless the exact candidate is confirmed visible on disk after
an uncertain commit; in that case it is applied and Settings warns that survival
after a power loss is uncertain. Concurrent saves are serialized, and requests
already in progress keep their original policy. Configuration uses the Settings
form rather than an environment variable.

**Réglages → Identité et accès web** provides three application preferences:

- **Nom du lapin:** 1–64 characters, displayed in the interface and MQTT device
  discovery. Changing it republishes discovery without changing the machine
  identity, MQTT topics or entity identifiers. It does not change the hostname.
- **Domaines autorisés:** up to 32 exact hostnames, one per line, such as
  `amand.lettron.fr`. Do not include a scheme, port, path, wildcard or IP address.
  Matching ignores case, a final dot and the request port; subdomains require
  their own entry. An empty list allows any syntactically valid Host. Changes
  apply immediately to all web routes, including login and hotspot onboarding.
- **Durée de connexion:** 1 hour, 1 day or 7 days (default). Both the cookie and
  server token expire at a fixed deadline from login or initial password setup;
  activity does not extend it. Changes apply to newly issued sessions. Existing
  sessions keep their original deadline; restarting the app clears all sessions.

If the domain list prevents access, connect directly to the rabbit's numeric
local IP, or `http://10.41.0.1` while connected to its Wi-Fi hotspot. Recovery
requires an actual TCP destination matching the numeric Host and a peer outside
the trusted proxy list. A broad trusted CIDR containing your browser's peer
address also disables this recovery path; prefer exact proxy addresses. Password,
CSRF and physical-presence requirements still apply. Only loopback `GET`/`HEAD`
requests to `/healthz` bypass domain restrictions for boot qualification.

These preferences use `/data/nabos/preferences.json`, mode `0600`, with serialized
atomic writes. They do not change `application.json` or device-core settings.
Missing preferences use the defaults above. An existing invalid or unreadable
file is preserved and blocks named-host and trusted-proxy access until repaired
through direct-IP Settings; the load error remains visible there. A visible
write with uncertain durability applies immediately and shows a warning.
Older software slots ignore these preferences, including domain restrictions
and session duration, while retaining the application settings and password.

The proxy must preserve the incoming public `Host`, remove client-supplied
`X-Forwarded-Prefix` and `X-Ingress-Path`, and replace client-supplied
`X-Forwarded-Proto` with one authoritative `http` or `https` value. Check this
through the complete proxy chain: trusting the final TCP peer does not make a
forwarded client header trustworthy. `X-Forwarded-Host` and `Forwarded` are ignored.
The application does not rewrite Origin.

For a path prefix, set `X-Forwarded-Prefix` to the public path, for example
`/nabaztag`. This works with reverse proxies such as
[Traefik's StripPrefix middleware](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/stripprefix/).
Home Assistant ingress can use `X-Ingress-Path` instead, for example
`/api/ingress/nabaztag`. Both headers use the same validation; if both are present,
their values must match. For a proxy at the site root, omit both path headers.

For trusted peers, duplicate, conflicting or list-valued scheme/path headers are
rejected with HTTP 400. A path must contain only nonempty segments of ASCII letters,
digits, `_` and `-`, each separated by one `/`, with no trailing slash. Full
URLs, dot segments, encoded characters, backslashes, queries, fragments and
whitespace are rejected.
The proxy removes this prefix from incoming request paths; NabOS adds it to
links, forms, redirects, cookies, Wi-Fi requests and the Mastodon OAuth callback.
HTTPS marks cookies Secure, and their Path is the prefix followed by `/`.

Health checks and initial hotspot admission continue to use the actual socket
addresses. Forwarded client addresses do not confer local or physical access.

## Health and testing

Loopback-only `GET /healthz` returns
`{hardware: bool, device: bool, engine: bool, version: string}` and fails when a
required runtime component is not ready. Home Assistant is optional.
Before confirming the RAUC slot, the root health script also requires the three
active units, `DeviceCore1.Manager.Ready`, `NabHardware1.Ready`, persistent data
mounts and real TagTagTag playback/capture cards. It does not use device-core HTTP.

```sh
cargo build --locked --manifest-path core/Cargo.toml
(cd services && NABOS_INTEGRATION=1 go test -race -count=1 -skip '^TestEndToEnd$' ./tests/integration ./cmd/nabos)
```

The full `TestEndToEnd` scenario requires root and distinct service UIDs. CI and
`image/test.sh` run it in private mount/network namespaces with a temporary
account database and a private EXTERNAL bus; host accounts are unchanged.
Simulation requires an explicit private `NABOS_DEVICE_BUS_ADDRESS` for hardware
and Go, and `DEVICE_CORE_BUS_ADDRESS` for device-core. It must never use the host
system bus. Hardware event injection exists only in simulation.
The integration harness accepts `NABOS_HARDWARE_BIN`, `DEVICE_CORE_BIN` and
`NABOS_BIN` command overrides. `image/test.sh` supplies wrappers around the
shipped binaries, using their target loader (QEMU ARM1176 for ARMv6), from a
throwaway copy of the image. `MOSQUITTO` selects the Home Assistant fixture
broker. `DBUS_DAEMON` can select an alternative private test bus. Simulation does not qualify physical drivers or systemd confinement;
use the [release checklist](release-checklist.md) on both boards.
