//! Host network interface discovery and `/proc/net/dev` traffic accounting.
//! Zero subprocesses: reads `/proc/net/dev`, `/proc/net/route`, and `/proc/net/ipv6_route`.

use std::collections::{BTreeMap, HashMap};
use std::sync::Mutex;
use std::time::Instant;

use chrono::{DateTime, Utc};
use uuid::Uuid;

use crate::protocol::{NicTrafficAck, NicTrafficBucket, NicTrafficReport};

const MAX_PENDING_BUCKETS: usize = 7 * 24 * 60; // 7 days of 1-minute buckets
const MAX_REPORT_BUCKETS: usize = 240;

#[derive(Debug, Clone, Copy, Default)]
pub struct NicCounters {
    pub rx_bytes: u64,
    pub tx_bytes: u64,
}

#[derive(Debug, Clone, Default)]
pub struct NicLiveSnapshot {
    pub active_interface: String,
    pub default_interface: String,
    pub interfaces: Vec<String>,
    pub rx_rate: u64,
    pub tx_rate: u64,
}

struct NicState {
    session: String,
    configured_interface: String,
    active_interface: String,
    prev_counters: Option<NicCounters>,
    prev_sampled_at: Option<Instant>,
    rx_rate: u64,
    tx_rate: u64,
    open_minute: i64,
    open_rx: u64,
    open_tx: u64,
    /// Closed UTC-minute buckets keyed by minute start timestamp (Unix seconds).
    pending: BTreeMap<i64, NicCounters>,
    in_flight: Option<NicTrafficReport>,
    next_sequence: u64,
}

pub struct NicSampler {
    state: Mutex<NicState>,
}

impl Default for NicSampler {
    fn default() -> Self {
        Self::new()
    }
}

impl NicSampler {
    pub fn new() -> Self {
        Self {
            state: Mutex::new(NicState {
                session: Uuid::new_v4().to_string(),
                configured_interface: String::new(),
                active_interface: String::new(),
                prev_counters: None,
                prev_sampled_at: None,
                rx_rate: 0,
                tx_rate: 0,
                open_minute: 0,
                open_rx: 0,
                open_tx: 0,
                pending: BTreeMap::new(),
                in_flight: None,
                next_sequence: 1,
            }),
        }
    }

    /// Updates the panel-configured interface name (`""` = auto-detect default route NIC).
    pub fn set_configured_interface(&self, iface: String) {
        let iface = iface.trim().to_string();
        let Ok(mut st) = self.state.lock() else {
            return;
        };
        if st.configured_interface == iface {
            return;
        }
        st.configured_interface = iface;
        // Reset previous counter baseline so switching NICs never generates a bogus jump.
        st.prev_counters = None;
        st.prev_sampled_at = None;
        st.rx_rate = 0;
        st.tx_rate = 0;
        // Close open minute under the previous interface before switching.
        if st.open_minute > 0 && (st.open_rx > 0 || st.open_tx > 0) {
            let minute = st.open_minute;
            let open_rx = st.open_rx;
            let open_tx = st.open_tx;
            let entry = st.pending.entry(minute).or_default();
            entry.rx_bytes = entry.rx_bytes.saturating_add(open_rx);
            entry.tx_bytes = entry.tx_bytes.saturating_add(open_tx);
            st.open_rx = 0;
            st.open_tx = 0;
        }
    }

    /// Samples `/proc/net/dev` and updates instantaneous rates and UTC-minute accounting buckets.
    pub fn sample(&self, now_utc: DateTime<Utc>) -> NicLiveSnapshot {
        let raw_dev = std::fs::read_to_string("/proc/net/dev").unwrap_or_default();
        let all_counters = parse_proc_net_dev(&raw_dev);
        let default_iface = detect_default_interface(&all_counters);
        let interfaces = list_candidate_interfaces(&all_counters, &default_iface);
        self.sample_from(&all_counters, &interfaces, &default_iface, now_utc, Instant::now())
    }

    fn sample_from(
        &self,
        all_counters: &HashMap<String, NicCounters>,
        interfaces: &[String],
        default_iface: &str,
        now_utc: DateTime<Utc>,
        now_mono: Instant,
    ) -> NicLiveSnapshot {
        let Ok(mut st) = self.state.lock() else {
            return NicLiveSnapshot::default();
        };

        let target = if !st.configured_interface.is_empty()
            && all_counters.contains_key(&st.configured_interface)
        {
            st.configured_interface.clone()
        } else if !default_iface.is_empty() && all_counters.contains_key(default_iface) {
            default_iface.to_string()
        } else if let Some(first) = interfaces.first() {
            first.clone()
        } else {
            String::new()
        };

        if target != st.active_interface {
            // If interface actually switched and we have unacked data for old interface, keep pending tied to active.
            st.prev_counters = None;
            st.prev_sampled_at = None;
            st.rx_rate = 0;
            st.tx_rate = 0;
            st.active_interface = target.clone();
        }

        let current_minute = (now_utc.timestamp() / 60) * 60;
        if st.open_minute > 0 && current_minute > st.open_minute {
            if st.open_rx > 0 || st.open_tx > 0 {
                let minute = st.open_minute;
                let open_rx = st.open_rx;
                let open_tx = st.open_tx;
                let entry = st.pending.entry(minute).or_default();
                entry.rx_bytes = entry.rx_bytes.saturating_add(open_rx);
                entry.tx_bytes = entry.tx_bytes.saturating_add(open_tx);
                while st.pending.len() > MAX_PENDING_BUCKETS {
                    if let Some((&oldest, _)) = st.pending.iter().next() {
                        st.pending.remove(&oldest);
                    } else {
                        break;
                    }
                }
            }
            st.open_rx = 0;
            st.open_tx = 0;
            st.open_minute = current_minute;
        } else if st.open_minute == 0 {
            st.open_minute = current_minute;
        }

        if let Some(&cur) = all_counters.get(&target) {
            if let (Some(prev), Some(prev_at)) = (st.prev_counters, st.prev_sampled_at) {
                let elapsed = now_mono.saturating_duration_since(prev_at).as_secs_f64();
                // Counter reset (reboot / wrap / driver reload): treat delta as 0 instead of bogus spike.
                let drx = if cur.rx_bytes >= prev.rx_bytes {
                    cur.rx_bytes - prev.rx_bytes
                } else {
                    0
                };
                let dtx = if cur.tx_bytes >= prev.tx_bytes {
                    cur.tx_bytes - prev.tx_bytes
                } else {
                    0
                };
                if elapsed > 0.1 {
                    st.rx_rate = ((drx as f64) / elapsed).round() as u64;
                    st.tx_rate = ((dtx as f64) / elapsed).round() as u64;
                }
                st.open_rx = st.open_rx.saturating_add(drx);
                st.open_tx = st.open_tx.saturating_add(dtx);
            }
            st.prev_counters = Some(cur);
            st.prev_sampled_at = Some(now_mono);
        }

        NicLiveSnapshot {
            active_interface: st.active_interface.clone(),
            default_interface: default_iface.to_string(),
            interfaces: interfaces.to_vec(),
            rx_rate: st.rx_rate,
            tx_rate: st.tx_rate,
        }
    }

    /// Returns a snapshot of the most recently sampled rates/interface without mutating counters.
    pub fn latest_snapshot(&self) -> NicLiveSnapshot {
        let raw_dev = std::fs::read_to_string("/proc/net/dev").unwrap_or_default();
        let all_counters = parse_proc_net_dev(&raw_dev);
        let default_iface = detect_default_interface(&all_counters);
        let interfaces = list_candidate_interfaces(&all_counters, &default_iface);
        let Ok(st) = self.state.lock() else {
            return NicLiveSnapshot {
                active_interface: default_iface.clone(),
                default_interface: default_iface,
                interfaces,
                rx_rate: 0,
                tx_rate: 0,
            };
        };
        let active = if !st.active_interface.is_empty() {
            st.active_interface.clone()
        } else if !st.configured_interface.is_empty() {
            st.configured_interface.clone()
        } else {
            default_iface.clone()
        };
        NicLiveSnapshot {
            active_interface: active,
            default_interface: default_iface,
            interfaces,
            rx_rate: st.rx_rate,
            tx_rate: st.tx_rate,
        }
    }

    /// Returns an immutable closed-bucket report ready to send (or resend if unacked).
    pub fn next_report(&self) -> Option<NicTrafficReport> {
        let Ok(mut st) = self.state.lock() else {
            return None;
        };
        if let Some(report) = &st.in_flight {
            return Some(report.clone());
        }
        if st.pending.is_empty() || st.active_interface.is_empty() {
            return None;
        }
        let buckets: Vec<NicTrafficBucket> = st
            .pending
            .iter()
            .take(MAX_REPORT_BUCKETS)
            .map(|(&time, c)| NicTrafficBucket {
                time,
                rx_bytes: c.rx_bytes,
                tx_bytes: c.tx_bytes,
            })
            .collect();
        if buckets.is_empty() {
            return None;
        }
        let seq = st.next_sequence;
        st.next_sequence += 1;
        let report = NicTrafficReport {
            session: st.session.clone(),
            sequence: seq,
            interface: st.active_interface.clone(),
            buckets,
        };
        st.in_flight = Some(report.clone());
        Some(report)
    }

    /// Clears acknowledged buckets when Panel confirms durable storage.
    pub fn acknowledge(&self, ack: NicTrafficAck) {
        let Ok(mut st) = self.state.lock() else {
            return;
        };
        let Some(ref in_flight) = st.in_flight else {
            return;
        };
        if in_flight.session != ack.session || in_flight.sequence != ack.sequence {
            return;
        }
        let acked_times: Vec<i64> = in_flight.buckets.iter().map(|b| b.time).collect();
        for t in acked_times {
            st.pending.remove(&t);
        }
        st.in_flight = None;
    }
}

/// Discovers candidate network interfaces and the default route interface.
pub fn discover_interfaces() -> (Vec<String>, String) {
    let raw_dev = std::fs::read_to_string("/proc/net/dev").unwrap_or_default();
    let all_counters = parse_proc_net_dev(&raw_dev);
    let default_iface = detect_default_interface(&all_counters);
    let list = list_candidate_interfaces(&all_counters, &default_iface);
    (list, default_iface)
}

pub fn parse_proc_net_dev(content: &str) -> HashMap<String, NicCounters> {
    let mut map = HashMap::new();
    for line in content.lines().skip(2) {
        let Some((name_part, rest)) = line.split_once(':') else {
            continue;
        };
        let name = name_part.trim();
        if name.is_empty() {
            continue;
        }
        let cols: Vec<&str> = rest.split_whitespace().collect();
        if cols.len() < 9 {
            continue;
        }
        let rx = cols[0].parse::<u64>().unwrap_or(0);
        let tx = cols[8].parse::<u64>().unwrap_or(0);
        map.insert(
            name.to_string(),
            NicCounters {
                rx_bytes: rx,
                tx_bytes: tx,
            },
        );
    }
    map
}

fn detect_default_interface(all_counters: &HashMap<String, NicCounters>) -> String {
    if let Ok(route) = std::fs::read_to_string("/proc/net/route") {
        if let Some(iface) = parse_default_route_v4(&route) {
            if all_counters.contains_key(&iface) {
                return iface;
            }
        }
    }
    if let Ok(route6) = std::fs::read_to_string("/proc/net/ipv6_route") {
        if let Some(iface) = parse_default_route_v6(&route6) {
            if all_counters.contains_key(&iface) {
                return iface;
            }
        }
    }
    let mut candidates = list_candidate_interfaces(all_counters, "");
    candidates.sort();
    candidates.into_iter().next().unwrap_or_default()
}

pub fn parse_default_route_v4(content: &str) -> Option<String> {
    let mut best: Option<(u32, String)> = None;
    for line in content.lines().skip(1) {
        let cols: Vec<&str> = line.split_whitespace().collect();
        if cols.len() < 8 {
            continue;
        }
        let iface = cols[0];
        let dest = cols[1];
        let flags = u32::from_str_radix(cols[3], 16).unwrap_or(0);
        let metric = cols[6].parse::<u32>().unwrap_or(u32::MAX);
        // RTF_UP (0x1) and Destination == 00000000
        if dest == "00000000" && (flags & 0x1) != 0 && iface != "lo" {
            if best.as_ref().map(|(m, _)| metric < *m).unwrap_or(true) {
                best = Some((metric, iface.to_string()));
            }
        }
    }
    best.map(|(_, iface)| iface)
}

pub fn parse_default_route_v6(content: &str) -> Option<String> {
    let mut best: Option<(u32, String)> = None;
    for line in content.lines() {
        let cols: Vec<&str> = line.split_whitespace().collect();
        if cols.len() < 10 {
            continue;
        }
        let dest = cols[0];
        let prefix = cols[1];
        let metric = u32::from_str_radix(cols[5], 16).unwrap_or(u32::MAX);
        let flags = u32::from_str_radix(cols[8], 16).unwrap_or(0);
        let iface = cols[9];
        if dest == "00000000000000000000000000000000"
            && prefix == "00"
            && (flags & 0x1) != 0
            && iface != "lo"
        {
            if best.as_ref().map(|(m, _)| metric < *m).unwrap_or(true) {
                best = Some((metric, iface.to_string()));
            }
        }
    }
    best.map(|(_, iface)| iface)
}

pub fn is_virtual_interface(name: &str) -> bool {
    if name == "lo" {
        return true;
    }
    const VIRTUAL_PREFIXES: &[&str] = &[
        "docker",
        "veth",
        "br-",
        "virbr",
        "cni",
        "flannel",
        "cali",
        "tun",
        "tap",
        "utun",
        "wg",
        "tailscale",
        "sing",
        "kube-",
        "podman",
        "sit",
        "ip6tnl",
        "gre",
        "ip_vti",
        "ip6_vti",
        "ip6gre",
        "ifb",
        "dummy",
    ];
    VIRTUAL_PREFIXES.iter().any(|p| name.starts_with(p))
}

pub fn list_candidate_interfaces(
    all_counters: &HashMap<String, NicCounters>,
    default_iface: &str,
) -> Vec<String> {
    let mut list: Vec<String> = all_counters
        .keys()
        .filter(|name| !is_virtual_interface(name) || name.as_str() == default_iface)
        .cloned()
        .collect();
    list.sort();
    // Place default interface first for ergonomic UX.
    if !default_iface.is_empty() {
        if let Some(pos) = list.iter().position(|n| n == default_iface) {
            let def = list.remove(pos);
            list.insert(0, def);
        }
    }
    list
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn parses_proc_net_dev_and_filters_virtual() {
        let raw = "Inter-|   Receive                                                |  Transmit\n\
                   face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n\
                      lo: 1000 10 0 0 0 0 0 0 1000 10 0 0 0 0 0 0\n\
                    eth0: 5000 50 0 0 0 0 0 0 3000 30 0 0 0 0 0 0\n\
                 docker0: 200 2 0 0 0 0 0 0 100 1 0 0 0 0 0 0\n\
                    ens3: 9000 90 0 0 0 0 0 0 4000 40 0 0 0 0 0 0\n";
        let map = parse_proc_net_dev(raw);
        assert_eq!(map["eth0"].rx_bytes, 5000);
        assert_eq!(map["eth0"].tx_bytes, 3000);
        let list = list_candidate_interfaces(&map, "eth0");
        assert_eq!(list, vec!["eth0".to_string(), "ens3".to_string()]);
    }

    #[test]
    fn parses_default_route_v4_by_lowest_metric() {
        let route = "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n\
                     ens3\t00000000\t0100000A\t0003\t0\t0\t200\t00000000\t0\t0\t0\n\
                     eth0\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n";
        assert_eq!(parse_default_route_v4(route), Some("eth0".to_string()));
    }

    #[test]
    fn sampler_tracks_rates_buckets_reset_and_ack() {
        let sampler = NicSampler::new();
        let t0 = Instant::now();
        let m1 = DateTime::from_timestamp(1_700_000_040, 0).unwrap();
        let m2 = DateTime::from_timestamp(1_700_000_043, 0).unwrap();
        let m3 = DateTime::from_timestamp(1_700_000_105, 0).unwrap(); // next minute

        let mut c = HashMap::new();
        c.insert("eth0".into(), NicCounters { rx_bytes: 1000, tx_bytes: 500 });
        let ifaces = vec!["eth0".into()];

        // Prime
        let s1 = sampler.sample_from(&c, &ifaces, "eth0", m1, t0);
        assert_eq!(s1.rx_rate, 0);

        // +3000 rx, +1500 tx over 3s => 1000 B/s rx, 500 B/s tx
        c.insert("eth0".into(), NicCounters { rx_bytes: 4000, tx_bytes: 2000 });
        let s2 = sampler.sample_from(&c, &ifaces, "eth0", m2, t0 + Duration::from_secs(3));
        assert_eq!(s2.rx_rate, 1000);
        assert_eq!(s2.tx_rate, 500);
        assert!(sampler.next_report().is_none());

        // Cross minute boundary + counter reset (reboot): delta 0, previous minute closes
        c.insert("eth0".into(), NicCounters { rx_bytes: 100, tx_bytes: 50 });
        let _ = sampler.sample_from(&c, &ifaces, "eth0", m3, t0 + Duration::from_secs(65));

        let rep = sampler.next_report().expect("closed minute bucket");
        assert_eq!(rep.interface, "eth0");
        assert_eq!(rep.buckets.len(), 1);
        assert_eq!(rep.buckets[0].rx_bytes, 3000);
        assert_eq!(rep.buckets[0].tx_bytes, 1500);

        // Resending before ACK yields same sequence
        let rep2 = sampler.next_report().unwrap();
        assert_eq!(rep2.sequence, rep.sequence);

        // Acknowledge clears queue
        sampler.acknowledge(NicTrafficAck {
            session: rep.session,
            sequence: rep.sequence,
        });
        assert!(sampler.next_report().is_none());
    }
}
