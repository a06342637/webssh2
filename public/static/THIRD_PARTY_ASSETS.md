# Bundled third-party web assets

These files are committed under `public/static` and embedded into the WebSSH
binary at build time. The browser does not need a CDN connection.

| Component | Version | Local files | Upstream package |
| --- | --- | --- | --- |
| xterm.js | 5.3.0 + local CSS zoom fix | `vendor/xterm/xterm.min.css`, `vendor/xterm/xterm.min.js` | `xterm` |
| xterm FitAddon | 0.8.0 | `vendor/xterm/xterm-addon-fit.min.js` | `xterm-addon-fit` |
| xterm WebLinksAddon | 0.9.0 | `vendor/xterm/xterm-addon-web-links.min.js` | `xterm-addon-web-links` |
| xterm WebglAddon | 0.16.0 | `vendor/xterm/xterm-addon-webgl.min.js` | `xterm-addon-webgl` |
| xterm CanvasAddon | 0.5.0 | `vendor/xterm/xterm-addon-canvas.min.js` | `xterm-addon-canvas` |
| IronRDP WASM | 1.1.0 | `vendor/ironrdp/rdp_client.js`, `vendor/ironrdp/rdp_client_bg.wasm` | `ironrdp-wasm` |
| JetBrains Mono | 5.2.5 package snapshot | `fonts/jetbrains-mono-{400,700}.woff2` | `@fontsource/jetbrains-mono` |
| Noto Sans SC | 5.2.8 package snapshot | `fonts/noto-sans-sc-400.woff2` | `@fontsource/noto-sans-sc` |

The exact upstream versions are pinned above. CDN-generated source-map comments were
removed so the browser never probes for non-bundled map files. License texts are stored
in `vendor/licenses/`. Fontsource package snapshots redistribute the original
fonts under the SIL Open Font License 1.1.

xterm's mouse-coordinate helper is locally patched to convert displayed pixels
back to unscaled CSS pixels before hit testing. This fixes selection, link hits,
mouse reports and drag scrolling when the workspace uses CSS zoom. The patch is
reproducible with `node scripts/patch-xterm-zoom.cjs`; the remaining bundle is unchanged.

## SHA-256

```text
d9f1c41f4bc5e27c3e1d91008d54f131e744044ec69ef7f3f470e414a8bfd241  vendor/xterm/xterm-addon-fit.min.js
dcf829e4177c5a994ad533824c7440dd28ef47c6482039c7d6896a9b1f115183  vendor/xterm/xterm-addon-web-links.min.js
5b710a5a0e3806ceb97a3235d4cd7f965dedcc776cd45527d7bc4a34c1ae2f7f  vendor/xterm/xterm-addon-webgl.min.js
1037eb6b2defbf1bd49aafbc78840d16c9dffbebdbfe0313bc8678210ef6c36c  vendor/xterm/xterm-addon-canvas.min.js
3F39FD9B5CFFCBF1D37D7ADB186F4580E41CFFFC4288CECCA7231E95A9F86167  vendor/ironrdp/rdp_client.js
0E22CF04DF744A34DB2C8A4AEE703C0AB0CAB1B05393B3FBF72AFF3640E608E7  vendor/ironrdp/rdp_client_bg.wasm
7d3fba9c8eac69c33ee4122ba049498126bdf3dfb4cbdd8095f9e2fa72d0b79c  vendor/xterm/xterm.min.css
31905821d7d5c498a043fe5048db4f932c746fa1c98995a83a724757036003de  vendor/xterm/xterm.min.js
14425ba9c695763c1547f48a206b7aa60350a33ae23de09f0407877f3fcd89eb  fonts/jetbrains-mono-400.woff2
d0d4e818808f2a0ba39b2b09d1989366f63494e295f003c7ef436697378507e8  fonts/jetbrains-mono-700.woff2
eb385eca10dd39caff881c38338aefccecfaec6b42cc016fbe81434e388d6c3a  fonts/noto-sans-sc-400.woff2
```
