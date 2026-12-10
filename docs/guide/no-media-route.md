# No picture after joining a room

English · [简体中文](./no-media-route.zh-CN.md)

<a id="no-picture-after-joining-a-room-no-media-route-available"></a>

## No media route available

Use this page if you see “No media route available”, “Couldn’t connect a media route” or “Connected, but no video arrived”.
“Connected, but no video arrived” means the connection works but the picture never reached you, so first ask the host to check their preview.

Ask whether another viewer can see the picture. If someone can, go to [only my picture is missing](#i-get-no-picture-but-other-viewers-can-watch). If nobody can watch, ask the host to check their preview.

If you joined over a LAN or virtual LAN, ask the Host to [allow Piik’s UDP media through their firewall](./troubleshooting.md#local-invitation-will-not-open). On Android, also [check the virtual LAN connection](./troubleshooting.md#android-cannot-open-a-virtual-lan-invitation).

- **The App says the local preview is unavailable but sharing continues.** The host can reconnect their preview from **Playback settings**. Check [viewer connections](#nobody-gets-a-picture) separately.
- **The shared source itself is blank.** Ask the host to share an open window, such as a browser window. Once it appears in the preview, open the invitation again. [Start sharing](./sharing.md#start-sharing)
- **The host can see the picture.** Follow [nobody gets a picture](#nobody-gets-a-picture).

## I get no picture, but other viewers can watch

- **Try another browser.** Open the same invitation there. If the picture plays, you can keep watching in that browser. [Connection settings in the original browser](./network.md#browser-webrtc-restrictions)
- **Try another network.** Open the same **public invitation** using mobile data or a phone hotspot. If the picture plays, you can keep watching on that network.
- **Only friends on mobile data are stuck.** Some mobile networks cannot connect directly to the Host. Ask them to try Wi-Fi, or ask the Host to [allow a relay](./sharing.md#relay-and-privacy-mode).
- **Only people who joined later are stuck.** Ask someone who can watch to keep the room open. If their **My relay limit** is **0**, they can raise it under **Playback settings → Connection**. The other viewers can then reload. [Forwarding limits](./sharing.md#connection-preferences)

## Nobody gets a picture

If the invitation is public, first ask one viewer to open the same link on mobile data. If the picture plays there, check [restrictions on the original network](./network.md#campus-networks-and-strict-nat).

- **Friends are on different networks and a direct connection still fails.** Everyone can [join the same virtual LAN](./network.md#optional-a-virtual-lan). The Host looks up their own device’s IPv4 address in the networking tool, then selects the matching address in Piik App under **Local room → Local invitation address**. Once sharing starts, the Host sends friends the complete new invitation link.
- **You have a site that can relay media.** Ask its operator to confirm media forwarding (SFU) is enabled or Agora relay is configured. The Host turns off **Privacy mode** on that site, picks a **Relay method** if the site offers Agora, starts sharing, and sends the new room invitation. Piik then uses that relay when a direct connection fails; **Force Relay** sends viewers through it straight away. [Relay and privacy mode](./sharing.md#relay-and-privacy-mode) · [Use Piik App with an existing site](./getting-started.md#use-app-with-an-existing-site)

![The viewer’s “No media route available” message with the Troubleshooting link.](../assets/guide/viewer-route-failure.en.png#gh-light-mode-only)
![The viewer’s “No media route available” message with the Troubleshooting link.](../assets/guide/viewer-route-failure.en.dark.png#gh-dark-mode-only)

If you can’t open the room page, see [how to join your friend’s room](./troubleshooting.md#i-cant-join-my-friends-room). If the picture plays but you can’t hear it, see [sound help](./sound-help.md).
