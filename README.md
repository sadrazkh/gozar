<div align="center">

<img src="web/static/favicon.svg" width="72" alt="">

# Gozar

**English** · [فارسی](README.fa.md)

[![CI](https://github.com/sadrazkh/gozar/actions/workflows/ci.yml/badge.svg)](https://github.com/sadrazkh/gozar/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/sadrazkh/gozar?color=008f94)](https://github.com/sadrazkh/gozar/releases/latest)
[![Licence](https://img.shields.io/badge/licence-AGPL--3.0-b7791f)](LICENSE)

</div>

Run your own small CDN on one server. People point their domain at your IP, you carry their traffic to their real server, and a panel tells you who used how much.

The part most reverse proxies lack: Gozar has its own DNS server that answers **by country**. Visitors who benefit from your server go through it. Everybody else gets the origin's address and never costs you a byte.

```
                        ┌─ visitor in Iran ────►  your server  ────►  origin
  example.com  ──DNS──►─┤
                        └─ visitor elsewhere ──────────────────────►  origin
```

One binary, one SQLite file, no other services. One command installs it, the rest happens in the browser. The panel is in Persian and English, light and dark, and works on a phone.

![The panel's overview: which countries pass through the server and which go straight to the origin](docs/images/panel-en.jpg)

**Contents:** [What it does](#what-it-does) · [Connecting a domain](#three-ways-to-connect-a-domain) · [Domains on Cloudflare](#domains-that-stay-on-cloudflare) · [Install](#install) · [First steps](#first-steps) · [Good to know](#good-to-know) · [Troubleshooting](#troubleshooting) · [Operating it](#operating-it) · [Development](#development)

## What it does

- **Reverse proxy** for HTTP/1.1, HTTP/2 and WebSocket, several origins per domain with health checks and failover
- **Geo-aware DNS**: only the countries you choose, or everybody but them, go through the edge
- **Automatic HTTPS** with Let's Encrypt, or your own certificate
- **Quotas per domain**: daily, monthly, 30-day or one-off, counted live. When one runs out: send visitors to the origin, stop, or slow down
- **Expiry dates**, a speed limit, requests per IP, connection limits, blocked countries and networks
- **Edge cache** for static files
- **Statistics**: traffic, countries, status codes, live requests, and how many visitors bypassed your server
- **Reports** for any days in the last 400, for the whole system or one domain, to print, save as PDF or open in Excel (CSV)
- **Usage page** you can share with each customer, without an account
- **Alerts** by webhook or Telegram

![A report of the last 30 days: totals, traffic per day and every domain with its share](docs/images/report-en.jpg)

## Three ways to connect a domain

| | What the customer enters | Countries can be split | Good for |
|---|---|---|---|
| **A record** | `A → your IP` | No, everybody comes to you | The quickest start |
| **CNAME** | `CNAME → abc123.cdn.example.com` | Yes | Subdomains such as `www` or `app` |
| **NS** | Your two name servers at the registrar | Yes | Whole domains, `example.com` included |

This is how DNS works, not a limit of Gozar: an A record is one fixed answer for the whole world. To answer differently per country, the question has to reach your DNS server, which takes a CNAME or NS record.

One entry in the panel can hold many names, `example.com`, `www.example.com` and `shop.example.com` for instance. They share one quota, one set of limits and one set of statistics. Give a name its own entry to count it separately.

### Domains that stay on Cloudflare

The customer keeps their DNS at Cloudflare, or any other provider, and adds one record there. Your name servers are not involved.

- **Subdomains**: a CNAME to the address the panel shows. Countries can be split.
- **The bare domain**, `example.com`: an A record to your IP. Everybody arrives at your server, and visitors from other countries can at most be redirected to the origin's own hostname.
- Set both to **DNS only** (grey cloud). With the orange cloud, Cloudflare stands between the visitors and you, and neither countries nor visitor addresses are right.

A CNAME on the bare domain is accepted by Cloudflare but looked up by Cloudflare itself, so your server cannot tell where the visitor is.

## Install

You need a Linux server (x86-64 or ARM64, systemd) with a public IP and these ports free and open: `80`, `443`, `8443` (TCP) and `53` (UDP and TCP).

```bash
curl -fsSLO https://github.com/sadrazkh/gozar/releases/latest/download/install.sh && sudo bash install.sh
```

It takes a few seconds and ends with a link. **Open the link in your browser**: there you choose your username and password and enter your domain, and the setup is done. The browser warns about the certificate at first, continue anyway.

![The setup page: username, password, server IP and domain](docs/images/setup-en.jpg)

The link belongs to you alone, so nobody who finds the panel's address can take the server over. It works until the setup is done. If you lose it, `sudo gozar setup` prints a new one.

No access to GitHub from the server? Download `gozar-linux-amd64` and `install.sh` from the [releases](https://github.com/sadrazkh/gozar/releases) on another machine, copy both over, and run `sudo bash install.sh ./gozar-linux-amd64`.

If a firewall is active, open the ports. With `ufw`:

```bash
sudo ufw allow 80,443,8443,53/tcp
sudo ufw allow 53/udp
```

Many hosting providers have a second firewall in their own control panel.

**Upgrade**: download `install.sh` again and run it the same way. Domains, settings and statistics stay.

## First steps

1. If you entered a domain during the setup, create the records the last page shows, where that domain's DNS is hosted. With `example.com` they are:

   | Name | Type | Value | |
   |---|---|---|---|
   | `panel.example.com` | A | your IP | The panel's own address, with a valid certificate |
   | `ns1.cdn.example.com` | A | your IP | The edge zone, for telling countries apart |
   | `ns2.cdn.example.com` | A | your IP | |
   | `cdn.example.com` | NS | `ns1.cdn.example.com` | |
   | `cdn.example.com` | NS | `ns2.cdn.example.com` | |

   The page checks them and says when they work. You can also do this later, or change the names, under **Settings → Server and DNS** and **Panel and SSL**.
2. Add a domain. The panel shows exactly what the customer has to enter and checks it for you.

Without a domain of your own only the A-record method works, which needs nothing but the server's IP.

For NS customers, some registrars want the name servers registered as host objects with their IP before they accept them.

## Good to know

- **Your server carries every byte twice**, in from the origin and out to the visitor. The panel counts the visitor side. Check how your provider bills.
- **Country detection follows the visitor's DNS resolver.** Many resolvers pass on part of the visitor's address, which makes it exact. Others, Cloudflare's 1.1.1.1 among them, do not, so a few visitors are sent the wrong way. The site works for them either way.
- **Moving visitors takes a moment.** DNS answers are cached for about a minute, so after a quota runs out Gozar keeps serving latecomers for 10 minutes instead of cutting them off. With an A record there is no DNS to move anybody: set a *direct hostname* and they are redirected there, otherwise they see a notice.
- **The origin needs its own valid certificate** when visitors can reach it directly.
- **Certificates and geo DNS**: Let's Encrypt checks domains from several countries. While it does, Gozar briefly answers everybody with its own address, then goes back to your rules.
- **One server is one point of failure.** If it goes down, so do the domains behind it, including their DNS in CNAME and NS mode. Keep backups (Settings → Backup).
- Use it for domains whose owners have asked you to. Gozar only serves hostnames you add; it cannot be used as an open proxy or open resolver.

## Troubleshooting

| What you see | Where to look |
|---|---|
| The panel does not open | Is port `8443` open in both firewalls? Is the service running, `systemctl status gozar`? |
| DNS is marked as wrong | Compare the customer's record with the one under *Connection*. Changes can take as long as the old record's TTL |
| No certificate | The name has to point at your server and port `80` has to be reachable from everywhere. The SSL tab shows the reason |
| Visitors get a 502 page | Your server cannot reach the origin. Check its address, port and HTTPS setting, and that its firewall lets your server in |
| Someone goes the wrong way | *Routing* has a simulator: enter their IP and see what they get, and why |
| Every country is unknown | The IP location database is missing. Download it under Settings → IP locations |

Ask your DNS server yourself, as a visitor from a given network:

```bash
dig @YOUR-IP abc123.cdn.example.com +subnet=5.160.0.0/16
```

## Operating it

```bash
systemctl status gozar                 # is it running?
journalctl -u gozar -f                 # logs
sudo gozar admin                       # forgot the password? prints a new one
sudo gozar setup                       # a new link for the first setup
sudo bash install.sh uninstall         # remove, keeps the data
```

Everything lives in `/var/lib/gozar`. To restore a backup, stop the service, put the file there as `gozar.db` (owner `gozar`), delete `gozar.db-wal` and `gozar.db-shm`, and start it again.

Ports and paths can be changed in `/etc/gozar.env`, followed by `systemctl restart gozar`:

| Variable | Default | |
|---|---|---|
| `GOZAR_HTTP`, `GOZAR_HTTPS` | `:80`, `:443` | Where visitors arrive |
| `GOZAR_DNS` | `auto` | Port 53 on every public address; `off` disables the DNS server |
| `GOZAR_PANEL` | `:8443` | The panel. `127.0.0.1:8443` keeps it off the internet, reach it through an SSH tunnel |
| `GOZAR_DEBUG` | | `1` for verbose logs |

## Development

Go is the only requirement. The panel is plain JavaScript, there is no build step.

```bash
go test ./...
go build -o gozar ./cmd/gozar
export GOZAR_DATA=./data GOZAR_HTTP=:8080 GOZAR_HTTPS=:8444 GOZAR_DNS=127.0.0.1:5353
./gozar setup && ./gozar serve
```

| Path | |
|---|---|
| `internal/engine` | Compiled configuration, the edge/direct decision, counters |
| `internal/dnsd`, `internal/geo` | DNS server, country lookup |
| `internal/edge`, `internal/cache` | Reverse proxy, limits, cache |
| `internal/certs`, `internal/checker` | Certificates, DNS and origin checks |
| `internal/api`, `web/static` | [Panel API](docs/API.md), panel |

## Licence

[AGPL-3.0](LICENSE). If you run a modified version as a service, you have to offer its users the source.

The panel includes the [Vazirmatn](https://github.com/rastikerdar/vazirmatn) font (OFL 1.1). Country data is downloaded at run time from [DB-IP](https://db-ip.com) (CC BY 4.0).
