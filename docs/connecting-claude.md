# Connecting Claude

The two connectors listen on loopback only:

| Connector | Local address | Tools |
|---|---|---|
| WhatsApp (read) | `http://127.0.0.1:8710/mcp` | the eight read-only tools |
| WhatsApp send | `http://127.0.0.1:8711/send` | send a text or a file, list the send-out folder, look a number up, start a chat, create a group |

Claude's servers call custom connectors over the internet, so each needs an
HTTPS address that forwards to the PC. Every request must carry its token
(`Authorization: Bearer <token>`); without it the connector answers 401.
Do not put a login page (such as Cloudflare Access) in front of them:
Claude's servers cannot get past it.

Pick one of the two ways below.

## Option A: Cloudflare Tunnel (your own domain)

Needs a domain on Cloudflare (a free plan is enough) and `cloudflared`
installed on the PC (https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/).

1. Create a tunnel and a DNS name for it, for example `wa.example.com`:

   ```bash
   cloudflared tunnel login
   ```

   ```bash
   cloudflared tunnel create wa-bridge
   ```

   ```bash
   cloudflared tunnel route dns wa-bridge wa.example.com
   ```

2. In the tunnel's config (`~/.cloudflared/config.yml`, or
   `/etc/cloudflared/config.yml` when it runs as a service), route the two
   paths and refuse everything else:

   ```yaml
   tunnel: wa-bridge
   credentials-file: /home/YOU/.cloudflared/<tunnel-id>.json
   ingress:
     - hostname: wa.example.com
       path: ^/mcp$
       service: http://127.0.0.1:8710
     - hostname: wa.example.com
       path: ^/send$
       service: http://127.0.0.1:8711
     - service: http_status:404
   ```

3. Run it as a service:

   ```bash
   sudo cloudflared service install
   ```

Your addresses are `https://wa.example.com/mcp` and
`https://wa.example.com/send`.

## Option B: Tailscale Funnel (no domain needed)

Needs Tailscale on the PC with Funnel allowed for it in the Tailscale admin
console (https://tailscale.com/kb/1223/funnel).

```bash
sudo tailscale funnel --bg --set-path /mcp http://127.0.0.1:8710/mcp
```

```bash
sudo tailscale funnel --bg --set-path /send http://127.0.0.1:8711/send
```

```bash
tailscale funnel status
```

Your addresses are `https://<pc-name>.<tailnet>.ts.net/mcp` and `/send`,
as the status shows.

## Check before adding them to Claude

From any machine, both must answer 401 without a token:

```bash
curl -s -o /dev/null -w '%{http_code}\n' -X POST https://wa.example.com/mcp
```

```bash
curl -s -o /dev/null -w '%{http_code}\n' -X POST https://wa.example.com/send
```

A 404 or 502 means the route is wrong or the connector is not running
(`systemctl status wa-bridge-mcp wa-bridge-send`).

## Add them in Claude

In Claude: Settings, Connectors, Add custom connector.

1. **WhatsApp**: URL `https://<your address>/mcp`, authentication by
   request header `Authorization: Bearer <READ token>`.
2. **WhatsApp send**: URL `https://<your address>/send`, authentication by
   request header `Authorization: Bearer <SEND token>`.

Then, in the send connector's tool settings, set `whatsapp_send_message`,
`whatsapp_send_file`, `whatsapp_start_chat` and `whatsapp_create_group` to
**ask every time**. The listing and lookup tools send nothing to anyone and
can be allowed.

Check in a new conversation: "what's the status of my WhatsApp bridge?"
should show your number(s) as linked and connected.

## Tokens

Each token is 256 random bits, shown once when it is made. Only its hash is
stored on the PC. To replace one (for example if it leaked), make a new one
and restart its connector; the old one stops working at once:

```bash
sudo -u wabridge /usr/local/bin/wa-bridge mcp-token
```

```bash
sudo systemctl restart wa-bridge-mcp
```

and for the send connector `send-token` and `wa-bridge-send`. Then update
the connector in Claude with the new token.
