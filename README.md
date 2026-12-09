# ESP RainMaker Neo - IoT Cloud

**Tools**

[![Try With Launchpad](https://img.shields.io/badge/Try_With-ESP_Launchpad-0066CC?logo=espressif)](https://espressif.github.io/esp-launchpad/?flashConfigURL=https://espressif.github.io/esp-rainmaker-neo-firmware/launchpad.toml)
&nbsp;
[![Download iOS App](https://img.shields.io/badge/Download-iOS_App-0066CC?logo=appstore)](https://apps.apple.com/us/app/esp-rainmaker-home/id1563728960)
&nbsp;
[![Download Android App](https://img.shields.io/badge/Download-Android_App-0066CC?logo=googleplay)](https://play.google.com/store/apps/details?id=com.espressif.novahome)
&nbsp;
[![esp-morpheus on PyPI](https://img.shields.io/pypi/v/esp-morpheus?label=esp-morpheus&logo=pypi&color=0066CC)](https://pypi.org/project/esp-morpheus/)

**Documentation**

[![ESP RainMaker Neo Website](https://img.shields.io/badge/ESP_RainMaker_Neo-Website-6F42C1?logo=espressif)](https://rainmaker.espressif.com)
&nbsp;
[![Documentation](https://img.shields.io/badge/ESP_RainMaker_Neo-Docs-6F42C1?logo=readthedocs)](https://docs.neo.rainmaker.espressif.com)

---

## Introduction

ESP RainMaker Neo is a serverless, open-source IoT cloud for ESP devices that you deploy into your own AWS account. It scales with your fleet and is pay-as-you-go. Devices connect over MQTT through AWS IoT. Phone apps, the admin dashboard and voice assistants reach the same backend over REST APIs and MQTT.

<p align="center">
  <img src="assets/architecture.svg" alt="ESP RainMaker Neo Architecture" width="800">
</p>

### Repositories

| Repository                                                                            | Holds                                            |
| ------------------------------------------------------------------------------------- | ------------------------------------------------ |
| [esp-rainmaker-neo](https://github.com/espressif/esp-rainmaker-neo)                   | (this repository) Cloud backend, admin dashboard |
| [esp-rainmaker-neo-firmware](https://github.com/espressif/esp-rainmaker-neo-firmware) | Device firmware SDK                              |
| [esp-rainmaker-home](https://github.com/espressif/esp-rainmaker-home)<br>[esp-rainmaker-neo-app-sdk-ts](https://github.com/espressif/esp-rainmaker-neo-app-sdk-ts)<br>[esp-rainmaker-neo-matter-app-sdk-ts](https://github.com/espressif/esp-rainmaker-neo-matter-app-sdk-ts) | ESP RainMaker Home phone app (iOS and Android)<br>ESP RainMaker Neo App SDK (TypeScript)<br>ESP RainMaker Neo Matter App SDK (TypeScript) |

---

## Get Started

There are three ways to use it, in increasing order of involvement:

1. [Quick start](https://docs.neo.rainmaker.espressif.com/docs/get-started?path=public): We host a public ESP RainMaker Neo deployment for facilitating evaluations and for hobbyists use. You don't need to do any cloud setup at all. Check out the detailed documentation [here](https://docs.neo.rainmaker.espressif.com/docs/get-started?path=public) for more information.
2. [Deploy in your own account](https://docs.neo.rainmaker.espressif.com/docs/get-started?path=packaged): Run the pre-built ESP RainMaker Neo cloud in your own AWS account. Check out the detailed documentation [here](https://docs.neo.rainmaker.espressif.com/docs/get-started?path=packaged) for more information.
3. [Built From Source](BUILD.md) (Built-From-Source ESP RainMaker Neo): Build, modify and deploy the cloud yourself. This repository holds the cloud backend, its infrastructure, the admin dashboard, docs, and the test tooling. See **[BUILD.md](BUILD.md)** for the full guide.

## Specs & Documents

The cloud specification is published at [docs.espressif.com/projects/esp-rainmaker-neo](https://docs.espressif.com/projects/esp-rainmaker-neo/en/latest/index.html). It lives as Markdown under [docs/en/specs/](docs/en/specs/), with [docs/en/index.md](docs/en/index.md) as the table of contents.

- [Cloud Specification](https://docs.espressif.com/projects/esp-rainmaker-neo/en/latest/index.html)
- [HTTP, MQTT, Events and MCP Reference](https://api.docs.neo.rainmaker.espressif.com)
- [esp-morpheus CLI Reference](https://api.docs.neo.rainmaker.espressif.com/cli/)
- [Glossary](docs/GLOSSARY.md)

## Contributing

Contributions are welcome — bug fixes, features, docs and tests alike. Start with [CONTRIBUTING.md](CONTRIBUTING.md).

Bug reports and feature requests go through the [issue templates](.github/ISSUE_TEMPLATE/); questions belong in [Discussions](https://github.com/espressif/esp-rainmaker-neo/discussions).

## Security

**Never report a security vulnerability in a public issue.** See [SECURITY.md](SECURITY.md) for the private reporting process and what to include.
