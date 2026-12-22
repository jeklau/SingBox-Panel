//! Periodic TCPing and native-socket ICMP Echo latency prober (zero subprocesses).

use std::collections::HashMap;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::sync::atomic::{AtomicU16, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use tokio::net::TcpStream;
use tokio::sync::{watch, Semaphore};

use crate::client::Client;
use crate::protocol::{LatencyReportEvt, LatencySampleItem, LatencyTargetSpec, MessageType};

const PROBE_TIMEOUT: Duration = Duration::from_secs(3);
const MAX_CONCURRENT_PROBES: usize = 8;
const MIN_INTERVAL_SECS: i32 = 15;
const DEFAULT_INTERVAL_SECS: i32 = 60;

static ICMP_SEQ: AtomicU16 = AtomicU16::new(1);

pub struct LatencyProber {
    tx: watch::Sender<Vec<LatencyTargetSpec>>,
    rx: watch::Receiver<Vec<LatencyTargetSpec>>,
}

impl Default for LatencyProber {
    fn default() -> Self {
        Self::new()
    }
}

impl LatencyProber {
    pub fn new() -> Self {
        let (tx, rx) = watch::channel(Vec::new());
        Self { tx, rx }
    }

    pub fn update_targets(&self, targets: Vec<LatencyTargetSpec>) {
        let _ = self.tx.send(targets);
    }

    pub async fn run(&self, client: Arc<Client>, mut shutdown: watch::Receiver<bool>) {
        let mut targets_rx = self.rx.clone();
        let mut last_run: HashMap<u64, Instant> = HashMap::new();
        let sem = Arc::new(Semaphore::new(MAX_CONCURRENT_PROBES));
        let mut ticker = tokio::time::interval(Duration::from_secs(5));
        ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);

        loop {
            tokio::select! {
                _ = shutdown.changed() => {
                    if *shutdown.borrow() {
                        return;
                    }
                }
                Ok(()) = targets_rx.changed() => {
                    // Prune state for removed targets so newly added targets fire promptly.
                    let current = targets_rx.borrow().clone();
                    last_run.retain(|id, _| current.iter().any(|t| t.id == *id));
                }
                _ = ticker.tick() => {
                    let targets = targets_rx.borrow().clone();
                    if targets.is_empty() {
                        continue;
                    }
                    let now = Instant::now();
                    let mut due = Vec::new();
                    for t in targets {
                        let interval = Duration::from_secs(
                            (if t.interval_seconds <= 0 { DEFAULT_INTERVAL_SECS } else { t.interval_seconds })
                                .max(MIN_INTERVAL_SECS) as u64,
                        );
                        let should_run = match last_run.get(&t.id) {
                            None => true,
                            Some(&prev) => now.saturating_duration_since(prev) >= interval,
                        };
                        if should_run {
                            last_run.insert(t.id, now);
                            due.push(t);
                        }
                    }
                    if due.is_empty() {
                        continue;
                    }

                    let mut handles = Vec::with_capacity(due.len());
                    for target in due {
                        let sem = Arc::clone(&sem);
                        handles.push(tokio::spawn(async move {
                            let _permit = sem.acquire_owned().await.ok()?;
                            Some(probe_once(&target).await)
                        }));
                    }

                    let mut samples = Vec::with_capacity(handles.len());
                    for h in handles {
                        if let Ok(Some(sample)) = h.await {
                            samples.push(sample);
                        }
                    }
                    if !samples.is_empty() {
                        let evt = LatencyReportEvt { samples };
                        client.send_event(MessageType::Latency, &evt).await;
                    }
                }
            }
        }
    }
}

pub async fn probe_once(target: &LatencyTargetSpec) -> LatencySampleItem {
    let sampled_at = chrono::Utc::now().timestamp();
    let res = match target.type_.to_ascii_lowercase().as_str() {
        "icmp" => probe_icmp(&target.host).await,
        _ => probe_tcping(&target.host, target.port).await,
    };
    match res {
        Some(ms) => LatencySampleItem {
            target_id: target.id,
            sampled_at,
            latency_ms: (ms * 10.0).round() / 10.0,
            ok: true,
        },
        None => LatencySampleItem {
            target_id: target.id,
            sampled_at,
            latency_ms: 0.0,
            ok: false,
        },
    }
}

pub async fn probe_tcping(host: &str, port: i32) -> Option<f64> {
    if host.trim().is_empty() || !(1..=65535).contains(&port) {
        return None;
    }
    let addr = resolve_host(host, port as u16).await?;
    let start = Instant::now();
    match tokio::time::timeout(PROBE_TIMEOUT, TcpStream::connect(addr)).await {
        Ok(Ok(stream)) => {
            let ms = start.elapsed().as_secs_f64() * 1000.0;
            drop(stream);
            Some(ms)
        }
        _ => None,
    }
}

async fn resolve_host(host: &str, port: u16) -> Option<SocketAddr> {
    if let Ok(ip) = host.parse::<IpAddr>() {
        return Some(SocketAddr::new(ip, port));
    }
    let addrs = tokio::time::timeout(
        PROBE_TIMEOUT,
        tokio::net::lookup_host((host, port)),
    )
    .await
    .ok()?
    .ok()?;
    let mut fallback: Option<SocketAddr> = None;
    for a in addrs {
        if a.is_ipv4() {
            return Some(a);
        }
        if fallback.is_none() {
            fallback = Some(a);
        }
    }
    fallback
}

/// Pure-Rust ICMP Echo probe (prefers unprivileged `SOCK_DGRAM` + `IPPROTO_ICMP`,
/// falls back to `SOCK_RAW` + `IPPROTO_ICMP`). Runs on a blocking pool slot so it
/// never stalls Tokio worker threads.
pub async fn probe_icmp(host: &str) -> Option<f64> {
    if host.trim().is_empty() {
        return None;
    }
    let addr = resolve_host(host, 0).await?;
    let ip = addr.ip();
    tokio::task::spawn_blocking(move || match ip {
        IpAddr::V4(v4) => icmp_v4_ping(v4, PROBE_TIMEOUT),
        IpAddr::V6(v6) => icmp_v6_ping(v6, PROBE_TIMEOUT),
    })
    .await
    .ok()?
}

pub fn internet_checksum(data: &[u8]) -> u16 {
    let mut sum = 0u32;
    let mut chunks = data.chunks_exact(2);
    for c in &mut chunks {
        sum += u16::from_be_bytes([c[0], c[1]]) as u32;
    }
    if let Some(&rem) = chunks.remainder().first() {
        sum += (rem as u32) << 8;
    }
    while (sum >> 16) != 0 {
        sum = (sum & 0xffff) + (sum >> 16);
    }
    !(sum as u16)
}

pub fn build_icmp_echo_request(icmp_type: u8, id: u16, seq: u16) -> [u8; 16] {
    let mut pkt = [0u8; 16];
    pkt[0] = icmp_type; // 8 for ICMPv4 Echo, 128 for ICMPv6 Echo
    pkt[1] = 0; // code
    pkt[4..6].copy_from_slice(&id.to_be_bytes());
    pkt[6..8].copy_from_slice(&seq.to_be_bytes());
    pkt[8..16].copy_from_slice(b"sbpanel!");
    if icmp_type == 8 {
        let csum = internet_checksum(&pkt);
        pkt[2..4].copy_from_slice(&csum.to_be_bytes());
    }
    pkt
}

fn open_icmp_socket(domain: libc::c_int, proto: libc::c_int) -> Option<(OwnedFd, bool)> {
    // Prefer unprivileged DGRAM ICMP socket first.
    let fd = unsafe { libc::socket(domain, libc::SOCK_DGRAM, proto) };
    if fd >= 0 {
        return Some((unsafe { OwnedFd::from_raw_fd(fd) }, true));
    }
    let fd = unsafe { libc::socket(domain, libc::SOCK_RAW, proto) };
    if fd >= 0 {
        return Some((unsafe { OwnedFd::from_raw_fd(fd) }, false));
    }
    None
}

fn set_recv_timeout(fd: libc::c_int, dur: Duration) {
    let tv = libc::timeval {
        tv_sec: dur.as_secs() as libc::time_t,
        tv_usec: dur.subsec_micros() as libc::suseconds_t,
    };
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            (&tv as *const libc::timeval).cast(),
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
    }
}

fn icmp_v4_ping(target: Ipv4Addr, timeout: Duration) -> Option<f64> {
    let (fd, is_dgram) = open_icmp_socket(libc::AF_INET, libc::IPPROTO_ICMP)?;
    let seq = ICMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let id = (std::process::id() & 0xffff) as u16;
    let pkt = build_icmp_echo_request(8, id, seq);

    let mut sa: libc::sockaddr_in = unsafe { std::mem::zeroed() };
    sa.sin_family = libc::AF_INET as libc::sa_family_t;
    sa.sin_addr = libc::in_addr {
        s_addr: u32::from_ne_bytes(target.octets()),
    };

    let start = Instant::now();
    let sent = unsafe {
        libc::sendto(
            fd.as_raw_fd(),
            pkt.as_ptr().cast(),
            pkt.len(),
            0,
            (&sa as *const libc::sockaddr_in).cast(),
            std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t,
        )
    };
    if sent < 0 {
        return None;
    }

    let deadline = start + timeout;
    let mut buf = [0u8; 512];
    loop {
        let rem = deadline.saturating_duration_since(Instant::now());
        if rem.is_zero() {
            return None;
        }
        set_recv_timeout(fd.as_raw_fd(), rem);
        let n = unsafe {
            libc::recvfrom(
                fd.as_raw_fd(),
                buf.as_mut_ptr().cast(),
                buf.len(),
                0,
                std::ptr::null_mut(),
                std::ptr::null_mut(),
            )
        };
        if n <= 0 {
            return None;
        }
        let data = &buf[..n as usize];
        let icmp = if is_dgram {
            data
        } else {
            if data.is_empty() {
                continue;
            }
            let ihl = ((data[0] & 0x0f) as usize) * 4;
            if data.len() < ihl + 8 {
                continue;
            }
            &data[ihl..]
        };
        if icmp.len() >= 8 && icmp[0] == 0 {
            let reply_seq = u16::from_be_bytes([icmp[6], icmp[7]]);
            let reply_id = u16::from_be_bytes([icmp[4], icmp[5]]);
            // On SOCK_DGRAM ICMP, kernel rewrites id to its assigned local port, so match seq.
            if reply_seq == seq && (is_dgram || reply_id == id) {
                return Some(start.elapsed().as_secs_f64() * 1000.0);
            }
        }
    }
}

fn icmp_v6_ping(target: Ipv6Addr, timeout: Duration) -> Option<f64> {
    let (fd, is_dgram) = open_icmp_socket(libc::AF_INET6, libc::IPPROTO_ICMPV6)?;
    let seq = ICMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let id = (std::process::id() & 0xffff) as u16;
    let pkt = build_icmp_echo_request(128, id, seq);

    let mut sa: libc::sockaddr_in6 = unsafe { std::mem::zeroed() };
    sa.sin6_family = libc::AF_INET6 as libc::sa_family_t;
    sa.sin6_addr = libc::in6_addr {
        s6_addr: target.octets(),
    };

    let start = Instant::now();
    let sent = unsafe {
        libc::sendto(
            fd.as_raw_fd(),
            pkt.as_ptr().cast(),
            pkt.len(),
            0,
            (&sa as *const libc::sockaddr_in6).cast(),
            std::mem::size_of::<libc::sockaddr_in6>() as libc::socklen_t,
        )
    };
    if sent < 0 {
        return None;
    }

    let deadline = start + timeout;
    let mut buf = [0u8; 512];
    loop {
        let rem = deadline.saturating_duration_since(Instant::now());
        if rem.is_zero() {
            return None;
        }
        set_recv_timeout(fd.as_raw_fd(), rem);
        let n = unsafe {
            libc::recvfrom(
                fd.as_raw_fd(),
                buf.as_mut_ptr().cast(),
                buf.len(),
                0,
                std::ptr::null_mut(),
                std::ptr::null_mut(),
            )
        };
        if n <= 0 {
            return None;
        }
        let icmp = &buf[..n as usize];
        if icmp.len() >= 8 && icmp[0] == 129 {
            let reply_seq = u16::from_be_bytes([icmp[6], icmp[7]]);
            let reply_id = u16::from_be_bytes([icmp[4], icmp[5]]);
            if reply_seq == seq && (is_dgram || reply_id == id) {
                return Some(start.elapsed().as_secs_f64() * 1000.0);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::net::TcpListener;

    #[test]
    fn icmp_echo_checksum_verifies_to_zero() {
        let pkt = build_icmp_echo_request(8, 0x1234, 0x0007);
        assert_eq!(pkt[0], 8);
        assert_eq!(internet_checksum(&pkt), 0);
    }

    #[tokio::test]
    async fn tcping_measures_loopback_and_handles_closed_port() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = listener.local_addr().unwrap().port() as i32;
        let accept_task = tokio::spawn(async move {
            let _ = listener.accept().await;
        });

        let target = LatencyTargetSpec {
            id: 1,
            name: "local".into(),
            type_: "tcping".into(),
            host: "127.0.0.1".into(),
            port,
            interval_seconds: 60,
        };
        let sample = probe_once(&target).await;
        assert!(sample.ok);
        assert!(sample.latency_ms >= 0.0 && sample.latency_ms < 1000.0);
        let _ = accept_task.await;

        // Invalid port returns loss immediately.
        let bad = LatencyTargetSpec {
            id: 2,
            name: "bad".into(),
            type_: "tcping".into(),
            host: "127.0.0.1".into(),
            port: 0,
            interval_seconds: 60,
        };
        let lost = probe_once(&bad).await;
        assert!(!lost.ok);
    }
}
