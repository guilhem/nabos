//! Hardware access. Each device is served by its own thread and reports
//! typed asynchronous events to the hardware service.

pub mod button;
pub mod cr14;
pub mod ears;
pub mod leds;
pub mod nfc;
pub mod rfid;

use crate::Config;
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};
use tokio::sync::{mpsc::UnboundedSender, oneshot};

pub type Tx = UnboundedSender<HwEvent>;

#[derive(Debug)]
pub enum HwEvent {
    Button(&'static str, Option<u64>),
    /// Manual ear movement: 0 left, 1 right.
    EarMoved(usize),
    Tag(TagEvent),
}

#[derive(Debug, Clone, Default)]
pub struct TagEvent {
    pub removed: bool,
    pub tech: &'static str,
    pub uid: Vec<u8>,
    pub support: &'static str,
    pub locked: bool,
    pub picture: Option<u8>,
    pub app: Option<u8>,
    pub data: Option<Vec<u8>>,
}

pub fn send(tx: &Tx, ev: HwEvent) {
    let _ = tx.send(ev);
}

/// Admission is fenced against cancellation under one lock. An admitted hardware
/// command is indivisible; cancellation only removes commands still waiting.
#[derive(Clone, Default)]
pub struct Cancel(Arc<std::sync::Mutex<bool>>);

impl Cancel {
    pub fn cancel(&self) {
        *self.0.lock().unwrap() = true;
    }
    pub fn same(&self, other: &Self) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
    pub fn is_cancelled(&self) -> bool {
        *self.0.lock().unwrap()
    }
    pub fn admit(&self) -> bool {
        !*self.0.lock().unwrap()
    }
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Tech {
    St25tb,
    T2t,
}

#[derive(Default)]
struct WritePhase {
    admitted: bool,
    canceled: bool,
    finished: bool,
}

#[derive(Clone, Default)]
pub struct WriteControl(Arc<std::sync::Mutex<WritePhase>>);

impl WriteControl {
    pub fn cancel(&self) {
        self.0.lock().unwrap().canceled = true;
    }
    pub fn uncertain(&self) -> bool {
        let phase = self.0.lock().unwrap();
        phase.admitted && !phase.finished
    }
    pub fn finish(&self) {
        self.0.lock().unwrap().finished = true;
    }
}

/// Nabaztag tag payload (block 7 onwards): "Nb" + picture + app, little endian,
/// then application data terminated by 0xFF and padded to 4 bytes.
pub fn encode_tag_data(picture: u8, app: u8, data: Option<&[u8]>) -> Vec<u8> {
    let mut out = vec![app, picture, b'b', b'N'];
    match data {
        Some(d) if !d.is_empty() => {
            out.extend_from_slice(d);
            if d.len() < 32 {
                out.push(0xFF);
            }
            while out.len() % 4 != 0 {
                out.push(0xFF);
            }
        }
        _ => out.extend_from_slice(&[0xFF; 4]),
    }
    out
}

/// Decode ST25TB blocks 7..=15 then system block 255 (40 bytes).
pub fn decode_st25tb(data: &[u8], ev: &mut TagEvent) {
    let system = u32::from_le_bytes([data[36], data[37], data[38], data[39]]);
    ev.locked = system & 0xFF80_0000 != 0xFF80_0000;
    if data[3] == b'N' && data[2] == b'b' {
        ev.picture = Some(data[1]);
        ev.app = Some(data[0]);
        ev.data = Some(data[4..36].to_vec());
        ev.support = "formatted";
    } else if data[..36].iter().any(|b| *b != 0xFF) {
        ev.support = "foreign-data";
    } else if ev.locked {
        ev.support = "locked";
    } else {
        ev.support = "empty";
    }
}

/// Supported ST25TB models (UID in protocol/little-endian order).
pub fn st25tb_compatible(uid_le: &[u8]) -> bool {
    let n = uid_le.len();
    n == 8
        && uid_le[n - 1] == 0xD0
        && uid_le[n - 2] == 0x02
        && [0x18, 0x30, 0x1C, 0x0C, 0x3C].contains(&(uid_le[n - 3] & 0xFC))
}

pub struct WriteReq {
    pub tech: Tech,
    pub uid: Vec<u8>,
    pub payload: Vec<u8>,
    pub deadline: Instant,
    pub cancel: Cancel,
    pub control: WriteControl,
    pub reply: oneshot::Sender<Result<(), String>>,
}

pub struct Rfid {
    kind: &'static str,
    model: &'static str,
    tx: std::sync::mpsc::Sender<WriteReq>,
}

impl WriteReq {
    pub fn stopped(&self) -> Option<&'static str> {
        if self.cancel.is_cancelled()
            || self.control.0.lock().unwrap().canceled
            || self.reply.is_closed()
        {
            Some("canceled")
        } else if Instant::now() >= self.deadline {
            Some("timeout")
        } else {
            None
        }
    }
    pub fn admit(&self) -> Result<(), String> {
        let canceled = self.cancel.0.lock().unwrap();
        let mut phase = self.control.0.lock().unwrap();
        if *canceled || phase.canceled || self.reply.is_closed() {
            return Err("canceled".into());
        }
        if Instant::now() >= self.deadline {
            return Err("timeout".into());
        }
        phase.admitted = true;
        Ok(())
    }
}

impl Rfid {
    fn detect(slot: Arc<OnceLock<Self>>, events: Tx) {
        let worker = move || {
            let Some(reader) = wait_for_reader(&events, Duration::from_secs(5), rfid::Reader::open)
            else {
                return;
            };
            let kind = reader.kind();
            let (tx, rx) = std::sync::mpsc::channel();
            let _ = slot.set(Self {
                kind,
                model: reader.model(),
                tx,
            });
            drop(slot);
            // A stopped reader may have an unconfirmed RF write. Only discovery retries.
            if let Err(e) = reader.run(rx, events) {
                error!("{kind} reader stopped: {e}");
            }
        };
        if let Err(e) = std::thread::Builder::new()
            .name("rfid".into())
            .spawn(worker)
        {
            warn!("RFID/NFC worker unavailable: {e}");
        }
    }

    pub fn start(&self, req: WriteReq) -> Result<(), String> {
        self.tx.send(req).map_err(|_| "reader stopped".to_string())
    }
}

fn wait_for_reader<T>(
    events: &Tx,
    delay: Duration,
    mut open: impl FnMut() -> std::io::Result<T>,
) -> Option<T> {
    let mut previous = None;
    while !events.is_closed() {
        match open() {
            Ok(reader) => return Some(reader),
            Err(e) => {
                let message = e.to_string();
                if previous.as_ref() != Some(&message) {
                    warn!("RFID/NFC unavailable: {message}");
                    previous = Some(message);
                }
                std::thread::sleep(delay);
            }
        }
    }
    None
}

pub type Status = (String, bool, String, String, bool, bool, String, i16, i16);

pub struct HwInfo {
    pub model: &'static str,
    pub simulated: bool,
}

pub struct Hw {
    pub leds: leds::Leds,
    pub ears: ears::Ears,
    pub rfid: Arc<OnceLock<Rfid>>,
    pub button: bool,
    pub info: HwInfo,
}

impl Hw {
    pub fn open(
        cfg: &Config,
        tx: Tx,
        presence: Option<crate::network::Presence>,
        ears: ears::Ears,
    ) -> Hw {
        let sim = cfg.simulate;
        let button = sim || button::spawn(&cfg.gpio_chip, cfg.button_gpio, tx.clone(), presence);
        let leds = leds::Leds::open(cfg);
        let rfid = Arc::default();
        if !sim {
            Rfid::detect(Arc::clone(&rfid), tx);
        }
        Hw {
            leds,
            ears,
            rfid,
            button,
            info: HwInfo {
                model: if sim { "simulated" } else { "2019_TAG" },
                simulated: sim,
            },
        }
    }

    pub fn status(&self) -> Status {
        let (left, right) = self.ears.snapshot();
        let reader = self.rfid.get();
        (
            reader.map_or(self.info.model, |r| r.model).into(),
            self.info.simulated,
            self.ears.status(0).into(),
            self.ears.status(1).into(),
            self.leds.available(),
            self.button,
            reader.map_or("none", |r| r.kind).into(),
            left,
            right,
        )
    }
    pub fn ready(&self) -> bool {
        self.button && self.leds.available() && !self.ears.broken(0) && !self.ears.broken(1)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn late_reader_updates_model_and_capability_together() {
        let (events, _rx) = tokio::sync::mpsc::unbounded_channel();
        let cfg = Config::from_env(true);
        let ears = ears::Ears::open(true, "/unused", events.clone());
        let hw = Hw::open(&cfg, events.clone(), None, ears);
        let initial = hw.status();
        assert_eq!(
            (initial.0.as_str(), initial.6.as_str()),
            ("simulated", "none")
        );

        let mut probes = 0;
        let reader = wait_for_reader(&events, Duration::ZERO, || {
            probes += 1;
            if probes == 1 {
                return Err(std::io::ErrorKind::NotFound.into());
            }
            Ok(Rfid {
                kind: "st25r391x",
                model: "2022_NFC",
                tx: std::sync::mpsc::channel().0,
            })
        })
        .unwrap();
        assert!(hw.rfid.set(reader).is_ok());
        let detected = hw.status();
        assert_eq!(probes, 2);
        assert_eq!(
            (detected.0.as_str(), detected.6.as_str()),
            ("2022_NFC", "st25r391x")
        );
        assert_eq!(detected.5, initial.5);
    }

    #[test]
    fn tag_data_roundtrip() {
        let enc = encode_tag_data(42, 5, Some(&[1]));
        assert_eq!(enc, vec![5, 42, b'b', b'N', 1, 0xFF, 0xFF, 0xFF]);
        let mut blocks = vec![0xFF; 40];
        blocks[..8].copy_from_slice(&enc);
        let mut ev = TagEvent::default();
        decode_st25tb(&blocks, &mut ev);
        assert_eq!(
            (ev.support, ev.picture, ev.app, ev.locked),
            ("formatted", Some(42), Some(5), false)
        );
        let mut empty = TagEvent::default();
        decode_st25tb(&[0xFF; 40], &mut empty);
        assert_eq!(empty.support, "empty");
        assert!(st25tb_compatible(&[1, 2, 3, 4, 5, 0x18, 0x02, 0xD0]));
        assert!(!st25tb_compatible(&[1, 2, 3, 4, 5, 0x40, 0x02, 0xD0]));
    }
}
