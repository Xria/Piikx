<p align="center"><img src="./docs/assets/brand-mark.svg" width="64" height="64" alt="Piik mascot"></p>
<h1 align="center">Piikx</h1>
<p align="center"><strong>Share the good stuff.</strong><br>Private screen sharing for you and up to 20 friends.</p>
<p align="center">
  <a href="https://github.com/Xria/Piikx/releases">Download</a> ·
  <a href="./docs/guide/README.md">User guide</a> ·
  <a href="https://github.com/TNTcraftHIM/Piik">Upstream Piik</a> ·
  <a href="https://demo.piik.tv">Upstream online site</a>
</p>
<p align="center">
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-36564f?style=flat-square" alt="License: MIT"></a>
  <img src="https://img.shields.io/badge/viewers-up_to_20-36564f?style=flat-square" alt="Up to 20 viewers">
  <img src="https://img.shields.io/badge/media-P2P_first-36564f?style=flat-square" alt="P2P-first media">
</p>
<p align="center">English · <a href="./README.zh-CN.md">简体中文</a></p>

Piikx is a customized edition of [Piik](https://github.com/TNTcraftHIM/Piik), the free,
open-source screen sharing tool for private live streams with friends: games, movie
nights, drawings and photos. Choose what to share and send an invitation; your friends
watch in their browsers. Piikx follows upstream releases and works the same way as Piik,
with additions such as Agora relay, one-to-one quality, AV1 and a total upload limit for
the Host. See [what Piikx adds](#what-piikx-adds).

<details open>
<summary>A little room · Show / hide animation</summary>

<p align="center"><img src="./site/assets/living-room.svg" width="720" height="472" alt="A host with a gold crown switches between a gamepad, paintbrush, camera and remote as friends watch games, drawings, photos and a film."></p>

</details>

[Features](#features) · [What Piikx adds](#what-piikx-adds) · [Get started](#get-started) · [Self-hosting](#self-hosting) · [Contributing](#contributing)

## Features

- **Watch without installing.** Friends join by invitation in a desktop or mobile browser.
- **Share from Piik App or an existing Piik site.** Choose a screen, window, browser tab or camera; available sources and audio depend on the platform.
- **Direct connections first.** Media travels between participants where possible (P2P). When a direct connection fails, a self-hosted site can relay media through its built-in SFU or through Agora.
- **Rooms you control.** Invitations, room codes and optional room passwords, for one host and up to 20 viewers.
- **Talk and chat together.** Join room voice, send messages and reactions, or enable on-screen chat.
- **Hand control to friends.** Share an App window or screen and approve remote control. Allow friends to play together with shared keyboard/mouse or supported gamepads; take control back at any time. [Setup guide](./docs/guide/remote-control.md).
- **Flexible viewing.** Light and dark themes, playback controls, picture-in-picture and a connection topology view.
- **One program to host a site.** Web UI, room management and optional media forwarding are packaged together.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./docs/assets/room-en-dark.png">
    <img src="./docs/assets/room-en-light.png" width="860" alt="Piik room: a shared game, playback controls, chat and friends on a sofa. The host wears a small gold crown.">
  </picture><br>
  <sub>Interface preview · Sample room with a generated game scene</sub>
</p>

## What Piikx adds

- **Agora relay.** On a site configured for Agora, the Host can choose **Agora economy** or
  **Agora low latency** under **Sharing settings → Connection settings → Relay method** so viewers who
  cannot connect by P2P watch through Agora. **Force Relay** skips P2P. Sharing settings show
  this month's quota and the current broadcast's usage; when the quota runs out, the share
  switches to P2P. [Relay settings](./docs/guide/sharing.md#relay-and-privacy-mode)
- **One-to-one quality.** When sharing a window or screen with the Windows App, set
  **Picture output** to **One-to-one quality** in the source picker. The App encodes only the
  original size and lowers the bitrate instead of the resolution when bandwidth is short.
  Bitrate caps rise to 12 Mbps for 1080p30 and 20 Mbps for 1080p60, and the slider covers
  2–50 Mbps. [One-to-one quality](./docs/guide/sharing.md#one-to-one-quality)
- **AV1.** **Video codec** adds **AV1**. Browser capture uses it only for direct viewers whose
  browsers decode AV1. App capture sends only AV1 when the GPU has an AV1 encoder and the
  site's relay supports AV1. [Where AV1 applies](./docs/guide/sharing.md#av1)
- **Total upload limit for the Host.** With several viewers, cap this device's total picture
  upload under **Sharing settings → Picture → Fine-tune picture → Total upload limit**; it is split evenly across
  the current outgoing streams. [Total upload limit](./docs/guide/sharing.md#total-upload-limit)
- **Encoder and adaptation preferences.** App capture can **Prefer speed** or **Prefer quality**;
  when bandwidth is short, choose **Clarity**, **Balanced** or **Fluency**. Windows native capture
  and Browser senders prefer H.264 High.
- **Version and refresh prompt.** The web Help menu and the App pages show the build version,
  for example `v2.9.0.161`. After the site updates, open pages show **New version** in the
  header; select **Refresh page** to load it. Server and App do not check upstream releases or
  contact the upstream website.
- **Windows native P2P interface.** With Clash TUN or another virtual adapter active, choose the
  network adapter that actually reaches the internet on the App launch page.
  [How to set it](./docs/guide/network.md#windows-app-and-clash-tun)
- **Diagnostic uploads.** With **Help → Debug** on, the Host's and viewers' web diagnostics are
  sent to the site every 5 minutes, and **Upload diagnostics** sends them at once. The Host can
  also collect every viewer's report in one step. [Report a problem](./docs/guide/troubleshooting.md#reporting-a-problem)
- **Character color.** Select the dot beside your nickname to recolor your character on the sofa.

## Get started

**Got an invitation?** Open the full link in a browser on your computer or phone. If the picture does not start automatically, select **Play**.

1. **Choose how to share.** To share a screen, window or tab from a browser, open the Piik site
   you use. Without one, you can try the upstream [online site](https://demo.piik.tv), which does
   not include the Piikx additions. A phone browser with camera access can share its camera.
   To share with Piik App, download `piik-app-windows-amd64.zip` from
   [Piikx Releases](https://github.com/Xria/Piikx/releases), extract all files and open
   `piik-app.exe`. To invite friends on another network, choose **Public invite**, then **Open Piik**.
2. Select **Start sharing** and choose what your friend will see. If you want to share sound, enable audio when the source picker offers it.
3. Once you see the preview, select **Copy** under **Admission** and send the full link to your friend. Keep the sharing tab open. If you use the App, keep it running too.

<p align="center"><img src="./docs/assets/quickstart.svg" width="640" alt="Choose a screen, send an invitation, watch together."></p>

Open **Interact → Voice** to talk together, with or without picture sharing.
The Host opens voice; everyone joins to listen and chooses when to turn on their microphone.

Piik follows your system language: Chinese or English, with English as the fallback.
Use **中 / EN / ✦** in the header to switch language or try the visual mode.
The App can create a local room or temporary public invitation, and stays
available to supply capture for an approved site. Keep it running while sharing.

[**Illustrated getting started →**](./docs/guide/getting-started.md) · [**Troubleshooting →**](./docs/guide/troubleshooting.md)

Piikx currently publishes the Windows x64 App only. On macOS, Linux and Android you can use the
[upstream Piik packages](https://github.com/TNTcraftHIM/Piik/releases), without the Piikx additions.

Browser capture requires HTTPS or `localhost`.
The App's temporary public link and the upstream online site use P2P and need a usable
UDP connection between participants. For campus
networks, failed media connections or virtual LANs, see [network checks and connection options](./docs/guide/network.md).

## Self-hosting

Deploy Piik Server to run a site for your group. Piikx publishes the Server as a Linux x64
Docker image.

<p><a href="./docs/operations/self-hosting.md#docker-compose"><img src="https://img.shields.io/badge/Deploy_with-Docker_Compose-2764c4?style=for-the-badge&amp;logo=docker&amp;logoColor=white" alt="Deploy Piik with Docker Compose"></a></p>

Download `piik-custom-<build>-amd64.tar` and its `.sha256` file from
[Piikx Releases](https://github.com/Xria/Piikx/releases), verify the checksum, then load the image:

```sh
docker load -i piik-custom-<build>-amd64.tar
```

This loads the image `piik-local:custom-<build>`. Prepare `compose.yaml` and `.env` as in the
[Docker Compose setup](./docs/operations/self-hosting.md#docker-compose), set `PIIK_IMAGE` in
`.env` to that image name, and start it. Other platforms can [run from source](./docs/README.md#run-from-source).
For a public site, configure your domain, HTTPS reverse proxy and STUN address. Room data is
stored in SQLite.

**Enable Agora relay:** create an Agora project that uses the "App ID + Token" secure mode, and
put its App ID and primary certificate in `AGORA_APP_ID` and `AGORA_APP_CERTIFICATE` in the
deployment's environment file. Agora relay also needs media forwarding (set `SFU_UDP_PORT` and
leave `SFU_ONLY` off). See [Agora picture relay](./docs/standards/configuration.md#agora-picture-relay)
for the monthly budget and other options.

[**Deploy your own site →**](./docs/operations/self-hosting.md) · [Configuration](./docs/standards/configuration.md) · [Run from source](./docs/README.md#run-from-source)

## Contributing

Report Piikx problems in [Piikx issues](https://github.com/Xria/Piikx/issues). Problems that
also affect upstream Piik, translations and general improvements are welcome in the
[upstream project](https://github.com/TNTcraftHIM/Piik); see [ways to contribute](./CONTRIBUTING.md#ways-to-help)
and [help translate Piik](./docs/guide/translating.md). Use the
[repository layout](./docs/standards/engineering.md#repository-layout) to find your way around.

## License

Piik-owned code is [MIT licensed](./LICENSE). Dependencies retain their own
[licenses and notices](./licenses/README.md). Agora relay uses a third-party commercial SDK
under Agora's terms of service.

## Relationship to upstream

Piikx is based on [TNTcraftHIM/Piik](https://github.com/TNTcraftHIM/Piik) and merges upstream
releases as they come out. Its version adds a fourth build number to the upstream version, for
example `v2.9.0.161`; a larger number is newer. The upstream [website](https://piik.tv),
[documentation](https://piik.tv/docs/?lang=en) and [online site](https://demo.piik.tv) describe
and run upstream Piik, without the Piikx additions.
