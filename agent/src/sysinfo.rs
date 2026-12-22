//! Host metrics reported to the panel (Linux /proc & syscalls; zero subprocesses, degrades gracefully).

use std::ffi::{CStr, CString};
use std::io::{BufRead, BufReader};
use std::net::{Ipv4Addr, Ipv6Addr, SocketAddr};
use std::path::Path;
use std::str::FromStr;
use std::sync::{Mutex, OnceLock};
use std::time::Duration;

use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;

const PUBLIC_IPV4_ENDPOINTS: &[&str] = &[
    "https://api4.ipify.org",
    "https://ipv4.icanhazip.com",
];

const PUBLIC_IPV6_ENDPOINTS: &[&str] = &[
    "https://api6.ipify.org",
    "https://ipv6.icanhazip.com",
];

struct StaticHostInfo {
    hostname: String,
    os: String,
    arch: String,
    kernel: String,
    cpu_model: String,
    cpu_cores: i32,
    virtualization: String,
}

#[derive(Debug, Default)]
struct CpuSampleState {
    prev_idle: u64,
    prev_total: u64,
    last_percent: Option<f64>,
}

/// Stateful `/proc/stat` CPU utilisation sampler (zero subprocesses).
#[derive(Debug, Default)]
pub struct CpuSampler {
    state: Mutex<CpuSampleState>,
}

impl CpuSampler {
    pub fn new() -> Self {
        let s = Self::default();
        // Prime initial counter so the first real call already has a baseline.
        let _ = s.sample();
        s
    }

    /// Reads `/proc/stat` and returns CPU usage percentage in `0.0..=100.0`.
    /// On the very first call (before a delta exists) returns `None`.
    pub fn sample(&self) -> Option<f64> {
        let content = std::fs::read_to_string("/proc/stat").ok()?;
        let (idle, total) = parse_proc_stat_cpu(&content)?;
        self.record_counters(idle, total)
    }

    pub fn last_percent(&self) -> Option<f64> {
        self.state.lock().ok().and_then(|s| s.last_percent)
    }

    fn record_counters(&self, idle: u64, total: u64) -> Option<f64> {
        let mut st = self.state.lock().ok()?;
        if st.prev_total != 0 && total > st.prev_total {
            let dt = total - st.prev_total;
            let di = idle.saturating_sub(st.prev_idle);
            if dt > 0 {
                let busy = dt.saturating_sub(di);
                let pct = (100.0 * (busy as f64) / (dt as f64)).clamp(0.0, 100.0);
                let rounded = (pct * 10.0).round() / 10.0;
                st.last_percent = Some(rounded);
            }
        }
        st.prev_idle = idle;
        st.prev_total = total;
        st.last_percent
    }
}

fn global_cpu_sampler() -> &'static CpuSampler {
    static SAMPLER: OnceLock<CpuSampler> = OnceLock::new();
    SAMPLER.get_or_init(CpuSampler::new)
}

fn kernel_release() -> String {
    let mut uts: libc::utsname = unsafe { std::mem::zeroed() };
    if unsafe { libc::uname(&mut uts) } != 0 {
        return String::new();
    }
    unsafe { CStr::from_ptr(uts.release.as_ptr()) }
        .to_string_lossy()
        .trim()
        .to_string()
}

fn static_host_info() -> &'static StaticHostInfo {
    static INFO: OnceLock<StaticHostInfo> = OnceLock::new();
    INFO.get_or_init(|| {
        let cpuinfo = std::fs::read_to_string("/proc/cpuinfo").unwrap_or_default();
        let (cpu_model, parsed_cores) = parse_cpu_info(&cpuinfo);
        let cpu_cores = std::thread::available_parallelism()
            .map(|n| n.get() as i32)
            .unwrap_or(parsed_cores)
            .max(parsed_cores);
        StaticHostInfo {
            hostname: hostname::get()
                .ok()
                .and_then(|h| h.into_string().ok())
                .unwrap_or_default(),
            os: os_pretty_name(),
            arch: go_arch(),
            kernel: kernel_release(),
            cpu_model,
            cpu_cores,
            virtualization: detect_virtualization(),
        }
    })
}

/// Snapshot of host metrics reported to the panel.
#[derive(Debug, Clone, Default)]
pub struct SysInfo {
    pub hostname: String,
    pub os: String,
    pub arch: String,
    pub kernel: String,
    pub cpu_model: String,
    pub cpu_cores: i32,
    pub virtualization: String,
    pub cpu_percent: Option<f64>,
    pub load1: f64,
    pub mem_used: u64,
    pub mem_total: u64,
    pub swap_used: u64,
    pub swap_total: u64,
    pub disk_used: u64,
    pub disk_total: u64,
    pub uptime: i64,
    pub singbox_uptime: i64,
}

/// Gathers host metrics. Arch is Go-style (`amd64` / `arm64`) for panel downloads.
/// Static host attributes (hostname, OS, arch, kernel, CPU model/cores, virtualization)
/// are cached once per process; only dynamic `/proc` counters and `statvfs("/")` are read per call.
pub async fn collect_sys_info() -> SysInfo {
    let base = static_host_info();
    let (mem_used, mem_total, swap_used, swap_total) = mem_and_swap_info();
    let (disk_used, disk_total) = root_disk_info();
    let uptime = uptime_seconds();
    let singbox_uptime = singbox_uptime_seconds(uptime);
    let cpu_percent = global_cpu_sampler().sample();
    SysInfo {
        hostname: base.hostname.clone(),
        os: base.os.clone(),
        arch: base.arch.clone(),
        kernel: base.kernel.clone(),
        cpu_model: base.cpu_model.clone(),
        cpu_cores: base.cpu_cores,
        virtualization: base.virtualization.clone(),
        cpu_percent,
        load1: load_avg1(),
        mem_used,
        mem_total,
        swap_used,
        swap_total,
        disk_used,
        disk_total,
        uptime,
        singbox_uptime,
    }
}

/// Asks IPv4-only endpoints for the host's public address over tcp4.
pub async fn detect_public_ipv4() -> String {
    detect_public_ip_from(PUBLIC_IPV4_ENDPOINTS, false).await
}

/// Asks IPv6-only endpoints for the host's public address over tcp6.
pub async fn detect_public_ipv6() -> String {
    detect_public_ip_from(PUBLIC_IPV6_ENDPOINTS, true).await
}

async fn detect_public_ip_from(endpoints: &[&str], ipv6: bool) -> String {
    for endpoint in endpoints {
        match fetch_ip_body(endpoint, ipv6).await {
            Ok(body) => {
                let trimmed = body.trim();
                if ipv6 {
                    if let Ok(addr) = Ipv6Addr::from_str(trimmed) {
                        return addr.to_string();
                    }
                } else if let Ok(addr) = Ipv4Addr::from_str(trimmed) {
                    return addr.to_string();
                }
            }
            Err(_) => continue,
        }
    }
    String::new()
}

async fn fetch_ip_body(endpoint: &str, ipv6: bool) -> anyhow::Result<String> {
    let url = url::Url::parse(endpoint)?;
    let host = url
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("missing host"))?
        .to_string();
    let port = url.port_or_known_default().unwrap_or(443);
    let use_tls = url.scheme() == "https";

    let mut addrs = tokio::net::lookup_host((host.as_str(), port)).await?;
    let addr: SocketAddr = addrs
        .find(|a| if ipv6 { a.is_ipv6() } else { a.is_ipv4() })
        .ok_or_else(|| anyhow::anyhow!("no matching IP family for {host}"))?;

    let connect = TcpStream::connect(addr);
    let stream = tokio::time::timeout(Duration::from_secs(2), connect).await??;
    stream.set_nodelay(true).ok();

    let path = if url.path().is_empty() {
        "/"
    } else {
        url.path()
    };

    let req = format!(
        "GET {path} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\nUser-Agent: singbox-panel-agent\r\n\r\n"
    );

    let body = if use_tls {
        let mut root_store = rustls::RootCertStore::empty();
        root_store.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
        let config = rustls::ClientConfig::builder()
            .with_root_certificates(root_store)
            .with_no_client_auth();
        let connector = tokio_rustls::TlsConnector::from(std::sync::Arc::new(config));
        let server_name = rustls::pki_types::ServerName::try_from(host.clone())
            .map_err(|_| anyhow::anyhow!("bad SNI"))?;
        let handshake = connector.connect(server_name, stream);
        let mut tls = tokio::time::timeout(Duration::from_secs(2), handshake).await??;
        tls.write_all(req.as_bytes()).await?;
        read_http_body_limited(&mut tls, 64).await?
    } else {
        let mut stream = stream;
        stream.write_all(req.as_bytes()).await?;
        read_http_body_limited(&mut stream, 64).await?
    };

    Ok(body)
}

async fn read_http_body_limited<S: AsyncReadExt + Unpin>(
    stream: &mut S,
    limit: usize,
) -> anyhow::Result<String> {
    let mut buf = Vec::with_capacity(512);
    let mut tmp = [0u8; 256];
    let deadline = tokio::time::Instant::now() + Duration::from_secs(2);
    loop {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        if remaining.is_zero() {
            break;
        }
        match tokio::time::timeout(remaining, stream.read(&mut tmp)).await {
            Ok(Ok(0)) => break,
            Ok(Ok(n)) => {
                buf.extend_from_slice(&tmp[..n]);
                if buf.len() > 4096 {
                    break;
                }
            }
            Ok(Err(_)) | Err(_) => break,
        }
        if buf.windows(4).any(|w| w == b"\r\n\r\n") && buf.len() > 64 {
            if let Ok(Ok(n)) =
                tokio::time::timeout(Duration::from_millis(200), stream.read(&mut tmp)).await
            {
                if n > 0 {
                    buf.extend_from_slice(&tmp[..n]);
                }
            }
            break;
        }
    }

    let text = String::from_utf8_lossy(&buf);
    if let Some(idx) = text.find("\r\n\r\n") {
        let status_line = text.lines().next().unwrap_or("");
        if !status_line.contains(" 200") {
            anyhow::bail!("non-200 response: {status_line}");
        }
        let body = text[idx + 4..].trim();
        let body: String = body.chars().take(limit).collect();
        Ok(body)
    } else {
        anyhow::bail!("incomplete HTTP response")
    }
}

/// Maps Rust/`uname` arch names to Go GOARCH values the panel expects.
pub fn go_arch() -> String {
    match std::env::consts::ARCH {
        "x86_64" => "amd64".to_string(),
        "aarch64" => "arm64".to_string(),
        other => other.to_string(),
    }
}

fn os_pretty_name() -> String {
    let data = std::fs::read_to_string("/etc/os-release").ok();
    if let Some(content) = data {
        for line in content.lines() {
            if let Some(v) = line.strip_prefix("PRETTY_NAME=") {
                return v.trim().trim_matches('"').to_string();
            }
        }
    }
    std::env::consts::OS.to_string()
}

pub fn parse_proc_stat_cpu(content: &str) -> Option<(u64, u64)> {
    let first = content.lines().next()?;
    let mut fields = first.split_whitespace();
    if fields.next()? != "cpu" {
        return None;
    }
    let mut total = 0u64;
    let mut idle = 0u64;
    let mut count = 0usize;
    for (idx, s) in fields.enumerate() {
        let v = s.parse::<u64>().unwrap_or(0);
        total = total.saturating_add(v);
        if idx == 3 || idx == 4 {
            // idle + iowait
            idle = idle.saturating_add(v);
        }
        count += 1;
    }
    if count < 4 {
        return None;
    }
    Some((idle, total))
}

pub fn parse_cpu_info(content: &str) -> (String, i32) {
    let mut model = String::new();
    let mut fallback = String::new();
    let mut cores = 0i32;
    for line in content.lines() {
        let Some((k, v)) = line.split_once(':') else {
            continue;
        };
        let key = k.trim();
        let val = v.trim();
        if key == "processor" {
            cores += 1;
        } else if key == "model name" && model.is_empty() && !val.is_empty() {
            model = collapse_spaces(val);
        } else if (key == "Model" || key == "Hardware" || key == "cpu model")
            && fallback.is_empty()
            && !val.is_empty()
        {
            fallback = collapse_spaces(val);
        }
    }
    if model.is_empty() {
        model = fallback;
    }
    (model, cores)
}

fn collapse_spaces(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn detect_virtualization() -> String {
    if Path::new("/.dockerenv").exists() {
        return "Docker".into();
    }
    if Path::new("/run/.containerenv").exists() {
        return "Podman".into();
    }
    if let Ok(cgroup) = std::fs::read_to_string("/proc/1/cgroup") {
        let lower = cgroup.to_ascii_lowercase();
        if lower.contains("docker") || lower.contains("containerd") {
            return "Docker".into();
        }
        if lower.contains("kubepods") {
            return "Kubernetes".into();
        }
        if lower.contains("lxc") {
            return "LXC".into();
        }
    }
    if Path::new("/proc/vz").exists() && !Path::new("/proc/bc").exists() {
        return "OpenVZ".into();
    }
    if let Ok(hv) = std::fs::read_to_string("/sys/hypervisor/type") {
        let t = hv.trim();
        if !t.is_empty() {
            if let Some(norm) = normalize_virt_hint(t) {
                return norm.into();
            }
        }
    }
    let dmi_paths = [
        "/sys/class/dmi/id/product_name",
        "/sys/class/dmi/id/sys_vendor",
        "/sys/class/dmi/id/bios_vendor",
        "/sys/class/dmi/id/board_vendor",
    ];
    for p in dmi_paths {
        if let Ok(v) = std::fs::read_to_string(p) {
            if let Some(norm) = normalize_virt_hint(&v) {
                return norm.into();
            }
        }
    }
    if let Ok(cpuinfo) = std::fs::read_to_string("/proc/cpuinfo") {
        if cpuinfo
            .lines()
            .any(|l| l.starts_with("flags") && l.split_whitespace().any(|f| f == "hypervisor"))
        {
            return "VM".into();
        }
    }
    "none".into()
}

pub fn normalize_virt_hint(raw: &str) -> Option<&'static str> {
    let lower = raw.trim().to_ascii_lowercase();
    if lower.is_empty() {
        return None;
    }
    if lower.contains("kvm")
        || lower.contains("qemu")
        || lower.contains("openstack")
        || lower.contains("google compute")
        || lower.contains("digitalocean")
        || lower.contains("hetzner")
        || lower.contains("vultr")
        || lower.contains("alibaba cloud")
        || lower.contains("tencent cloud")
        || lower.contains("amazon ec2")
        || lower.contains("bochs")
    {
        return Some("KVM");
    }
    if lower.contains("vmware") {
        return Some("VMware");
    }
    if lower.contains("xen") {
        return Some("Xen");
    }
    if lower.contains("hyper-v") || lower.contains("microsoft corporation") {
        return Some("Hyper-V");
    }
    if lower.contains("virtualbox") || lower.contains("innotek") || lower.contains("oracle") {
        return Some("VirtualBox");
    }
    if lower.contains("parallels") {
        return Some("Parallels");
    }
    if lower.contains("lxc") {
        return Some("LXC");
    }
    if lower.contains("openvz") {
        return Some("OpenVZ");
    }
    None
}

fn load_avg1() -> f64 {
    let data = match std::fs::read_to_string("/proc/loadavg") {
        Ok(d) => d,
        Err(_) => return 0.0,
    };
    data.split_whitespace()
        .next()
        .and_then(|s| s.parse().ok())
        .unwrap_or(0.0)
}

fn mem_and_swap_info() -> (u64, u64, u64, u64) {
    let f = match std::fs::File::open("/proc/meminfo") {
        Ok(f) => f,
        Err(_) => return (0, 0, 0, 0),
    };
    parse_meminfo(BufReader::new(f))
}

pub fn parse_meminfo<R: BufRead>(reader: R) -> (u64, u64, u64, u64) {
    let mut mem_total = 0u64;
    let mut mem_avail = 0u64;
    let mut swap_total = 0u64;
    let mut swap_free = 0u64;
    for line in reader.lines().flatten() {
        let mut fields = line.split_whitespace();
        let key = match fields.next() {
            Some(k) => k,
            None => continue,
        };
        let val = match fields.next().and_then(|v| v.parse::<u64>().ok()) {
            Some(v) => v,
            None => continue,
        };
        match key {
            "MemTotal:" => mem_total = val,
            "MemAvailable:" => mem_avail = val,
            "SwapTotal:" => swap_total = val,
            "SwapFree:" => swap_free = val,
            _ => {}
        }
    }
    mem_total = mem_total.saturating_mul(1024);
    mem_avail = mem_avail.saturating_mul(1024).min(mem_total);
    swap_total = swap_total.saturating_mul(1024);
    swap_free = swap_free.saturating_mul(1024).min(swap_total);
    (
        mem_total - mem_avail,
        mem_total,
        swap_total - swap_free,
        swap_total,
    )
}

fn root_disk_info() -> (u64, u64) {
    let path = CString::new("/").unwrap();
    let mut st: libc::statvfs = unsafe { std::mem::zeroed() };
    if unsafe { libc::statvfs(path.as_ptr(), &mut st) } != 0 {
        return (0, 0);
    }
    let frsize = if st.f_frsize > 0 {
        st.f_frsize as u64
    } else {
        st.f_bsize as u64
    };
    let total = (st.f_blocks as u64).saturating_mul(frsize);
    let free = (st.f_bfree as u64).saturating_mul(frsize).min(total);
    (total - free, total)
}

fn uptime_seconds() -> i64 {
    let data = match std::fs::read_to_string("/proc/uptime") {
        Ok(d) => d,
        Err(_) => return 0,
    };
    data.split_whitespace()
        .next()
        .and_then(|s| s.parse::<f64>().ok())
        .map(|v| v as i64)
        .unwrap_or(0)
}

/// Finds the running `sing-box` process via `/proc` (zero subprocesses) and computes
/// its elapsed runtime in seconds using `/proc/<pid>/stat` field 22 (`starttime`).
fn singbox_uptime_seconds(host_uptime_secs: i64) -> i64 {
    if host_uptime_secs <= 0 {
        return 0;
    }
    let clk_tck = unsafe { libc::sysconf(libc::_SC_CLK_TCK) };
    if clk_tck <= 0 {
        return 0;
    }
    let entries = match std::fs::read_dir("/proc") {
        Ok(e) => e,
        Err(_) => return 0,
    };
    let mut best_uptime = 0i64;
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(pid_str) = name.to_str() else {
            continue;
        };
        if !pid_str.bytes().all(|b| b.is_ascii_digit()) {
            continue;
        }
        let proc_dir = entry.path();
        let comm = match std::fs::read_to_string(proc_dir.join("comm")) {
            Ok(c) => c,
            Err(_) => continue,
        };
        if comm.trim() != "sing-box" {
            continue;
        }
        let stat = match std::fs::read_to_string(proc_dir.join("stat")) {
            Ok(s) => s,
            Err(_) => continue,
        };
        if let Some(up) = parse_proc_pid_uptime(&stat, host_uptime_secs, clk_tck as u64) {
            if up > best_uptime {
                best_uptime = up;
            }
        }
    }
    best_uptime
}

pub fn parse_proc_pid_uptime(stat_line: &str, host_uptime_secs: i64, clk_tck: u64) -> Option<i64> {
    if clk_tck == 0 {
        return None;
    }
    // Field 2 is `(<comm>)` which may contain spaces or parentheses; skip past the last ')'.
    let rparen = stat_line.rfind(')')?;
    let after = stat_line.get(rparen + 1..)?.trim();
    // After ')': field 3 is index 0, so field 22 (starttime) is index 19.
    let start_ticks = after.split_whitespace().nth(19)?.parse::<u64>().ok()?;
    let start_secs = (start_ticks / clk_tck) as i64;
    Some((host_uptime_secs - start_secs).max(0))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn parse_proc_stat_and_delta() {
        let s1 = "cpu  100 0 50 850 0 0 0 0 0 0\ncpu0 100 0 50 850 0 0 0 0 0 0\n";
        let s2 = "cpu  120 0 60 920 0 0 0 0 0 0\ncpu0 120 0 60 920 0 0 0 0 0 0\n";
        let (i1, t1) = parse_proc_stat_cpu(s1).unwrap();
        let (i2, t2) = parse_proc_stat_cpu(s2).unwrap();
        let sampler = CpuSampler::default();
        assert_eq!(sampler.record_counters(i1, t1), None);
        // dt = 100, di = 70 => busy = 30 => 30.0%
        assert_eq!(sampler.record_counters(i2, t2), Some(30.0));
    }

    #[test]
    fn parse_cpuinfo_x86_and_arm() {
        let x86 = "processor\t: 0\nmodel name\t: Intel(R)   N100\n\nprocessor\t: 1\nmodel name\t: Intel(R) N100\n";
        assert_eq!(parse_cpu_info(x86), ("Intel(R) N100".to_string(), 2));

        let arm = "processor\t: 0\nHardware\t: Raspberry Pi 5\n";
        assert_eq!(parse_cpu_info(arm), ("Raspberry Pi 5".to_string(), 1));
    }

    #[test]
    fn parse_meminfo_with_swap() {
        let raw = "MemTotal:       131072 kB\nMemAvailable:    98304 kB\nSwapTotal:      262144 kB\nSwapFree:       196608 kB\n";
        let (mu, mt, su, st) = parse_meminfo(Cursor::new(raw));
        assert_eq!(mt, 131072 * 1024);
        assert_eq!(mu, (131072 - 98304) * 1024);
        assert_eq!(st, 262144 * 1024);
        assert_eq!(su, (262144 - 196608) * 1024);
    }

    #[test]
    fn parse_singbox_stat_uptime() {
        let stat = "1234 (sing-box) S 1 1234 1234 0 -1 4194560 100 0 0 0 10 5 0 0 20 0 4 0 50000 1000 100";
        // starttime = 50000 ticks, clk_tck = 100 => started at 500s; host uptime 2000s => 1500s
        assert_eq!(parse_proc_pid_uptime(stat, 2000, 100), Some(1500));
    }

    #[test]
    fn virt_hint_normalization() {
        assert_eq!(normalize_virt_hint("Standard PC (Q35 + ICH9, 2009) QEMU"), Some("KVM"));
        assert_eq!(normalize_virt_hint("VMware Virtual Platform"), Some("VMware"));
        assert_eq!(normalize_virt_hint("Dell PowerEdge R640"), None);
    }
}
