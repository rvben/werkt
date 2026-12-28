# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/).

## [0.6.5](https://github.com/rvben/werkt/compare/v0.6.4...v0.6.5) - 2026-12-28

### Added

- **workflows**: surface job progress and step retries in the workspace ([0d8a3c5](https://github.com/rvben/werkt/commit/0d8a3c53ff27b629f75113eb0c6db6662118b943))
- **workflows**: resume dependent Python steps across worker restarts ([c0575fe](https://github.com/rvben/werkt/commit/c0575fea3026f01ef04bae13d5be0a251fd51e93))

### Fixed

- **runs**: give a later attempt its own time to wait for capacity ([9810117](https://github.com/rvben/werkt/commit/9810117e9c2af6266a4f6c1a78a23a5412c2e7fa))
- **husker**: let runs wait while Husker is unreachable ([f9f05f8](https://github.com/rvben/werkt/commit/f9f05f8529b1a79bf4cfd3d0e33b761706fed8d0))

## [0.6.4](https://github.com/rvben/werkt/compare/v0.6.3...v0.6.4) - 2026-12-26

### Added

- **runs**: replay failed offline state probes ([28ad92a](https://github.com/rvben/werkt/commit/28ad92a3060f9b74b2a6380a39c5aeb18d2c256d))
- **notifications**: let an automation link its notification to the record it changed ([f6ce061](https://github.com/rvben/werkt/commit/f6ce061308b16f2838a65035e287e4001795dc8f))

### Fixed

- **runs**: never overlap runs of an automation that forbids it ([8b3b312](https://github.com/rvben/werkt/commit/8b3b31216cf5d33b85c334384a229742dcb2bfaa))
- **husker**: do not hold up runs while another image is imported ([eae5001](https://github.com/rvben/werkt/commit/eae50015c95a0c55ba73b25cddee1871a1ff779b))
- **deploy**: finish a cancellation whose worker is gone ([1b2dadc](https://github.com/rvben/werkt/commit/1b2dadcdec24016404637d6e4e8fa4e1460d96f1))
- contain a panic to the run or deployment that caused it ([10be48f](https://github.com/rvben/werkt/commit/10be48fbe2272fd32f6e0cb0db70c754aa6d923f))
- **ntfy**: skip a message that cannot be stored ([3380ea5](https://github.com/rvben/werkt/commit/3380ea54bb9c757cabbe076e86ebe7bd4ee48d12))
- **manifest**: refuse more retries than a run can record ([86ea0ed](https://github.com/rvben/werkt/commit/86ea0ed5d573b4c5113256cb85130159acd739c5))
- **scheduler**: keep one failing schedule from stopping the others ([36f39ab](https://github.com/rvben/werkt/commit/36f39ab3a27aeed62eed415385c413add5e42d4a))
- fail runs and deployments whose stored record cannot be read ([d49d62b](https://github.com/rvben/werkt/commit/d49d62b7aede006481025b580324321b552fa0bb))
- **runs**: fail a run whose outcome the database refuses ([5ddefa0](https://github.com/rvben/werkt/commit/5ddefa07796468b53a0f929a22ba35ef0ab4614e))
- record outcomes whose logs or errors are not valid text ([e8381ef](https://github.com/rvben/werkt/commit/e8381ef45c564f92a21ec780c92fd7977a5c8fc1))
- **scheduler**: stop a schedule whose date never occurs ([e893cad](https://github.com/rvben/werkt/commit/e893cadada26b0653335e18e2c4bd19c550fb2d4))
- **manifest**: refuse a cron that holds only a time zone ([7cede2f](https://github.com/rvben/werkt/commit/7cede2f58ae3b4625d81bca36e808c2797519fd9))
- **authoring**: read draft schedules in full or stop with an error ([3d8c0c2](https://github.com/rvben/werkt/commit/3d8c0c292582b22903fdd5373e5db558058f1917))
- **authoring**: pin the default drafting model to jev-1.14.0 ([d1945a8](https://github.com/rvben/werkt/commit/d1945a83d40389bc65a5ffd79f17d4956a93543d))
- **runs**: defer Husker capacity denials without spending attempts ([c6d8655](https://github.com/rvben/werkt/commit/c6d8655a612c63fdc2fec23a4560ce9491446a08))
- **ci**: use portable tools for workflow security checks ([cc98c0d](https://github.com/rvben/werkt/commit/cc98c0d5ef333d6302e444bc258e730d6bf53fb7))
- **staging**: route deploys to the dedicated runner ([8f0e6df](https://github.com/rvben/werkt/commit/8f0e6df557943b63012fac7b2496b34c57cf4e7e))
- **notifications**: group run failures and report recoveries ([c04d065](https://github.com/rvben/werkt/commit/c04d0654968a854a775ad5126e460f7ab7213bad))
- **runner**: defer run attempts when Husker reserves memory ([ad5765d](https://github.com/rvben/werkt/commit/ad5765da93aedf7d63d1b4995e3284a94cad7424))
- **investigation**: report pull request numbers as not_an_issue ([29b1b64](https://github.com/rvben/werkt/commit/29b1b6445f590ef9c3d41be0af09a615fc9a0659))

## [0.6.3](https://github.com/rvben/werkt/compare/v0.6.2...v0.6.3) - 2026-10-31

### Fixed

- **deployments**: refuse to activate a revision that strands pending approvals ([ce3ede2](https://github.com/rvben/werkt/commit/ce3ede2291d0dafaadf219d2f8ce33714bf6d253))

## [0.6.2](https://github.com/rvben/werkt/compare/v0.6.1...v0.6.2) - 2026-10-12

### Added

- **investigations**: add supervised cloud issue dispatch ([f4624b9](https://github.com/rvben/werkt/commit/f4624b9c533ae63a04bbf1d6d2e2740a6cecdf36))

### Fixed

- **deployments**: answer a replayed key with the retry that repaired it ([ec0f7c5](https://github.com/rvben/werkt/commit/ec0f7c59259564735d1beb25001b8ff899afc2dd))
- **ci**: distinguish privacy fixtures and fail on scan errors ([b137322](https://github.com/rvben/werkt/commit/b137322609c6c5e289100013b690a5c6f10f8698))

## [0.6.1](https://github.com/rvben/werkt/compare/v0.6.0...v0.6.1) - 2026-10-05

### Added

- **approvals**: add a display-only image field ([eb67b5b](https://github.com/rvben/werkt/commit/eb67b5bc587fe7f08de6012c8a8e6b4343a793bc))

### Fixed

- **approvals**: store an approval that requests no fields ([6c31508](https://github.com/rvben/werkt/commit/6c31508be78b2d51bffeb625dfef3b02a0fbd3d7))

## [0.6.0](https://github.com/rvben/werkt/compare/v0.5.1...v0.6.0) - 2026-10-05

### Added

- **workspace**: dark surface hierarchy and a connected automation flow with measured ports, selection-aware inspectors, and direct access to run evidence.

### Fixed

- **workspace**: keep large source lists compact, wrap long historical identifiers, and adapt flow controls to narrow workspaces.
- **workspace**: clear recorded sources when returning to the definition view and distinguish missing logs and results from recorded evidence.

## [0.5.1](https://github.com/rvben/werkt/compare/v0.5.0...v0.5.1) - 2026-09-28

### Fixed

- **serve**: drain running attempts on shutdown and requeue them ([f454823](https://github.com/rvben/werkt/commit/f454823303d94933fdff336c207e3033c4142415))
- **husker**: retry rate-limited requests and stop leaking VMs ([5278113](https://github.com/rvben/werkt/commit/527811353c239d189f609e476a3e8af697b5be92))

## [0.5.0](https://github.com/rvben/werkt/compare/v0.4.1...v0.5.0) - 2026-09-21

### Added

- **authoring**: add BYOK Jev workflow drafting ([27e1090](https://github.com/rvben/werkt/commit/27e1090348b557b01857e3a79a88a830e3a7736a))
- **investigations**: retain supervised cloud handoffs and issue ownership ([38a9dd4](https://github.com/rvben/werkt/commit/38a9dd417c3a1f847b621b7960c6273659424688))
- **runner**: make automation state capacity configurable ([f5f97b9](https://github.com/rvben/werkt/commit/f5f97b982cb5e40ffc6ca513244c4897f052a926))

### Fixed

- **sdk**: preserve durable work and reject conflicting controls ([00a618c](https://github.com/rvben/werkt/commit/00a618cc2f409519c5340a474e1da2ca3b5ed201))

## [0.4.1](https://github.com/rvben/werkt/compare/v0.4.0...v0.4.1) - 2026-09-16

### Fixed

- **sdk**: say who a connector request is from ([d8bc7d3](https://github.com/rvben/werkt/commit/d8bc7d31dd0193d86380cb219bc6accc6bd9c68b))

## [0.4.0](https://github.com/rvben/werkt/compare/v0.3.2...v0.4.0) - 2026-09-14

### Added

- **workspace**: clarify automation operations UI ([b6d8e63](https://github.com/rvben/werkt/commit/b6d8e634e7ded669ff704b57c96853143c5f002d))
- **notifications**: support automation messages ([05e12d5](https://github.com/rvben/werkt/commit/05e12d5fb9e07c4a2282f0fb13970c729dd25a8e))
- **notifications**: add native Pushover delivery ([2121b50](https://github.com/rvben/werkt/commit/2121b505d092abcd226c2f88ff9de1f18d8037e3))
- **notifications**: add durable provider routing ([3da6b95](https://github.com/rvben/werkt/commit/3da6b95c08556dc1bbf403ce9dff232e41b2242e))
- **openai**: stream long audio transcriptions ([58a7fde](https://github.com/rvben/werkt/commit/58a7fdee1a9d853309d013e1e1db01c4ad4a1a03))
- **openai**: support multi-language transcription hints ([fbc438a](https://github.com/rvben/werkt/commit/fbc438a37008b8b0b7ee728a7ac20ce9ae93fae5))
- **openai**: allow transcription timeout overrides ([1e894ae](https://github.com/rvben/werkt/commit/1e894ae815079e9240267c05e5d490f997b42eb3))
- **runtime**: add verified FFmpeg tool ([98e66e7](https://github.com/rvben/werkt/commit/98e66e721ad57a44f38c8c4c70b97d70158e7a3c))
- **runtime**: resolve tools into immutable images ([6b1ed3d](https://github.com/rvben/werkt/commit/6b1ed3d19e6467d104ccf76b2b4db67dae86c8fe))

### Fixed

- **deployments**: identify a deployment by its package contents ([19d9dd4](https://github.com/rvben/werkt/commit/19d9dd41acbd7259e7a52546a0b96bab1ab343f5))
- **zoom**: authorize recording downloads by header ([02f37ce](https://github.com/rvben/werkt/commit/02f37ceb45e62b5f7398ca74fa199d863bec45f7))
- **webhooks**: accept provider-issued Zoom tokens ([9f2f451](https://github.com/rvben/werkt/commit/9f2f451f98df081bcce5dbf9e8633f439377f49b))
- **provenance**: verify tool environment v2 ([9c7d3b5](https://github.com/rvben/werkt/commit/9c7d3b5ffd357aeb8fa3bbaaa003c263366dc6d6))
- **runtime**: flush images before committing ([8bde302](https://github.com/rvben/werkt/commit/8bde3029cd659c5515291b495a5b07e6da0edf2d))
- **runtime**: persist published tool wrappers ([6c3737a](https://github.com/rvben/werkt/commit/6c3737a27ff582e675bb14985027ddc470448690))
- **runtime**: bind executables to catalog paths ([d5939ca](https://github.com/rvben/werkt/commit/d5939cad7275e6c41b5cb9c999406533ddfb6177))
- **runtime**: generate mise shims explicitly ([3e893c1](https://github.com/rvben/werkt/commit/3e893c106afd92c5000fce6b00845e010e11eb91))
- **runtime**: use portable static FFmpeg ([3be3df1](https://github.com/rvben/werkt/commit/3be3df10e2654186e5cb4edbf76e21d9bbdeb8d1))
- **runtime**: accept Husker stop response ([3717d03](https://github.com/rvben/werkt/commit/3717d03653377848ab77d4a478bde95b635024bd))
- **runtime**: allow Sigstore trust verification ([8a3c74e](https://github.com/rvben/werkt/commit/8a3c74ef3dbd24d653be863db642b22a9c429740))
- **runtime**: allow Python attestation verification ([07ec863](https://github.com/rvben/werkt/commit/07ec86306e78fe96ca586658530b7a0153cae2ea))
- **runtime**: avoid exhausting Husker upload limits ([0e1306d](https://github.com/rvben/werkt/commit/0e1306dbd281f0e8011b608843547ac9c2c048cc))

## [0.3.2](https://github.com/rvben/werkt/compare/v0.3.1...v0.3.2) - 2026-09-14

### Added

- **workspace**: add code-first automation flow ([c2f84ce](https://github.com/rvben/werkt/commit/c2f84ce6d23f0f5a07ee2bea82b63957e5dd74d0))

### Fixed

- **database**: record storage locations relative to the data directory ([6480191](https://github.com/rvben/werkt/commit/6480191a131b9cc2e3c1f3ba2a79acaf013c636b))
