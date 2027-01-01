# Changelog

All notable changes to LLMKube will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.11.6](https://github.com/defilantech/LLMKube/compare/v0.11.5...v0.11.6) (2027-01-01)


### Features

* **api:** add the MetalRuntime API and let spec.runtime name one ([#2775](https://github.com/defilantech/LLMKube/issues/2775)) ([cbfcff0](https://github.com/defilantech/LLMKube/commit/cbfcff035f33a40af375388ff47309002767cfdb))
* **catalog:** add validated vLLM and SGLang entries ([#2752](https://github.com/defilantech/LLMKube/issues/2752)) ([be9094c](https://github.com/defilantech/LLMKube/commit/be9094c31cf61ff73ecb2e74f32ac2dd6175d1a7))
* **multinode:** give each member its own model cache claim ([#2740](https://github.com/defilantech/LLMKube/issues/2740)) ([3575473](https://github.com/defilantech/LLMKube/commit/3575473f91495bef732d30b157ba7fbadfcd8453))
* **router:** add inline data classifier and guardrails callout ([#441](https://github.com/defilantech/LLMKube/issues/441)) ([#2749](https://github.com/defilantech/LLMKube/issues/2749)) ([7177d6d](https://github.com/defilantech/LLMKube/commit/7177d6dc34d7319f01d3a2e0bba9eed7261a68f2))
* **router:** add opt-in stateless MCP server endpoint ([#2730](https://github.com/defilantech/LLMKube/issues/2730)) ([#2751](https://github.com/defilantech/LLMKube/issues/2751)) ([8842afd](https://github.com/defilantech/LLMKube/commit/8842afdfc6555172cf0a1e3d5c1f7976c9ee911b))


### Bug Fixes

* **agent:** write no stopped status for a service resumed before markStopped ([#2774](https://github.com/defilantech/LLMKube/issues/2774)) ([2652f35](https://github.com/defilantech/LLMKube/commit/2652f35451de79c5d5e333b6d8330b5beb68100c))
* **controller:** clear stale Available and Degraded conditions once their cause is gone ([#2773](https://github.com/defilantech/LLMKube/issues/2773)) ([ef092da](https://github.com/defilantech/LLMKube/commit/ef092da64ac728326b558a64c708d4f4f35e71f4))
* **controller:** upgrade default SGLang images to v1.0.1 ([#2777](https://github.com/defilantech/LLMKube/issues/2777)) ([7cff349](https://github.com/defilantech/LLMKube/commit/7cff349c1f7638978793e36f942c287c803e0db9))

## [0.11.5](https://github.com/defilantech/LLMKube/compare/v0.11.4...v0.11.5) (2026-12-28)


### Features

* **attestation:** bump socair-verify to v0.2.0 for LEAD-reviewed attestations ([#2726](https://github.com/defilantech/LLMKube/issues/2726)) ([867fcd4](https://github.com/defilantech/LLMKube/commit/867fcd46afbeb3009edb91698b6746150caaf969))
* **cli:** show runtime settings in catalog info ([#2723](https://github.com/defilantech/LLMKube/issues/2723)) ([0026688](https://github.com/defilantech/LLMKube/commit/00266887bcd500305ded9c87d417212889595318))
* **lora:** multi-runtime LoRAAdapter and adapter-aware routing ([#2739](https://github.com/defilantech/LLMKube/issues/2739)) ([7687e7a](https://github.com/defilantech/LLMKube/commit/7687e7a0145b54ecb4ffcc9bada3debdbd517c97))
* **metal:** remove model downloads no Model references ([#2721](https://github.com/defilantech/LLMKube/issues/2721)) ([65fb7a4](https://github.com/defilantech/LLMKube/commit/65fb7a42519a32f8b2e6f3a7a647a1fc89e179e4))
* **modelrouter:** report when the Gateway namespace is not watched ([#2724](https://github.com/defilantech/LLMKube/issues/2724)) ([0572970](https://github.com/defilantech/LLMKube/commit/05729702e89639cdf350f1ea79f1e3606418d9c1))
* **router:** add AnyLoaded ModelPool activation mode ([#2737](https://github.com/defilantech/LLMKube/issues/2737)) ([74d00b6](https://github.com/defilantech/LLMKube/commit/74d00b6807bfcb6b1e39b3fe22dcec82af614b53))
* **router:** follow a ModelPool's spec.activeMember ([#2728](https://github.com/defilantech/LLMKube/issues/2728)) ([8803565](https://github.com/defilantech/LLMKube/commit/8803565f24a44827be67c2f3e7b55ff6ef322a01))
* **router:** request-level flow control with priority tiers and load shedding ([#2738](https://github.com/defilantech/LLMKube/issues/2738)) ([f3fe4c4](https://github.com/defilantech/LLMKube/commit/f3fe4c440ec5e0446fe180a9242323e36d38b54d))


### Bug Fixes

* **router:** hand off quarantine during pooled dispatch retries ([#2699](https://github.com/defilantech/LLMKube/issues/2699)) ([90f92ee](https://github.com/defilantech/LLMKube/commit/90f92eeb1cc865b84f6301e248bc3882c9feed4b))


### Documentation

* add M5 GPU efficiency milestone and refresh M3 governance scope ([#2736](https://github.com/defilantech/LLMKube/issues/2736)) ([efe6baa](https://github.com/defilantech/LLMKube/commit/efe6baa5055de7bfbd1c4829221799a616716da2))
* clarify CPU-only install notes and uninstall cleanup ([#2725](https://github.com/defilantech/LLMKube/issues/2725)) ([8e2da4c](https://github.com/defilantech/LLMKube/commit/8e2da4c322afa191b26456a1185844f894b08633))

## [0.11.4](https://github.com/defilantech/LLMKube/compare/v0.11.3...v0.11.4) (2026-12-22)


### Features

* **api:** set terminationGracePeriodSeconds on InferenceService pods ([#2710](https://github.com/defilantech/LLMKube/issues/2710)) ([e1ba9f1](https://github.com/defilantech/LLMKube/commit/e1ba9f1f4cdbb16807b54fb2a7c723c0be633a78))
* **controller:** warn when a GPU service loads every layer on CPU ([#2713](https://github.com/defilantech/LLMKube/issues/2713)) ([2ba2edd](https://github.com/defilantech/LLMKube/commit/2ba2edd6e40bb2594a80c4fe2dbc2cf42f6f1b2f))
* **modelpool:** let members stay resident side by side with resident Sets ([#2705](https://github.com/defilantech/LLMKube/issues/2705)) ([ce2ae1b](https://github.com/defilantech/LLMKube/commit/ce2ae1b84f2e84cf8ba28251c4271ac6ae69f669))
* **network-isolation:** auto-prefetch remote models under Strict and support s3:// prefetch ([#2706](https://github.com/defilantech/LLMKube/issues/2706)) ([f2b34cb](https://github.com/defilantech/LLMKube/commit/f2b34cb4dee8f392bd56fb3a11ce10607fe8ac35))
* **runtime:** add Dlúth as a native in-cluster inference backend ([#2714](https://github.com/defilantech/LLMKube/issues/2714)) ([8542a63](https://github.com/defilantech/LLMKube/commit/8542a63a28ed08701bf9fab7201de31917842473))


### Bug Fixes

* **router:** route multipart/form-data requests on their model field ([#2704](https://github.com/defilantech/LLMKube/issues/2704)) ([6ccc25c](https://github.com/defilantech/LLMKube/commit/6ccc25c521c62e14fdc13d8267fd960c60b50b2c))


### Documentation

* **foreman:** say Meitheal has shipped and name the last Foreman release ([#2645](https://github.com/defilantech/LLMKube/issues/2645)) ([d5081b2](https://github.com/defilantech/LLMKube/commit/d5081b2a924f3970c4042a9fb069ac96f2c21639))

## [0.11.3](https://github.com/defilantech/LLMKube/compare/v0.11.2...v0.11.3) (2026-12-15)


### Features

* add controller-managed NetworkPolicy isolation for InferenceService ([#2696](https://github.com/defilantech/LLMKube/issues/2696)) ([1d93cb0](https://github.com/defilantech/LLMKube/commit/1d93cb033bcbc570e54eae5f1a197bf9cf795caa))
* **api:** keep the runtime cache on a claim of its own ([#2681](https://github.com/defilantech/LLMKube/issues/2681)) ([058a7c8](https://github.com/defilantech/LLMKube/commit/058a7c88d09404dfaaf6189a21b4d97d5f036fc8))
* **cli:** write through LaunchAgent plist and systemd unit symlinks in metal join ([#2700](https://github.com/defilantech/LLMKube/issues/2700)) ([f226704](https://github.com/defilantech/LLMKube/commit/f22670403b08f16511635ac635a2a2e8d6279a9f))
* **modelpool:** let a group of members own the slot together ([#2668](https://github.com/defilantech/LLMKube/issues/2668)) ([15157e4](https://github.com/defilantech/LLMKube/commit/15157e4383b1758f048841965e4a73124c152359))
* **model:** verify Socair directory attestations for multi-file Models ([#2686](https://github.com/defilantech/LLMKube/issues/2686)) ([a4f4832](https://github.com/defilantech/LLMKube/commit/a4f483227fb576d810d63d8978087bb264fac764))


### Bug Fixes

* **controller:** allow the runtime cache under --model-cache-prep=never ([#2680](https://github.com/defilantech/LLMKube/issues/2680)) ([c2cd0b7](https://github.com/defilantech/LLMKube/commit/c2cd0b741f3ee6a0b9110465ceae5c8ec5573b24))
* **modelpool:** pin DRA members' image pullers to nodes publishing their devices ([#2679](https://github.com/defilantech/LLMKube/issues/2679)) ([740557c](https://github.com/defilantech/LLMKube/commit/740557cf074931547b7534c4b27ac5aa5f2a687e))

## [0.11.2](https://github.com/defilantech/LLMKube/compare/v0.11.1...v0.11.2) (2026-12-12)


### Features

* add the radiance runtime ([#2641](https://github.com/defilantech/LLMKube/issues/2641)) ([60d90ce](https://github.com/defilantech/LLMKube/commit/60d90ce5f8da10dc9ffa18f0f69e0e8943564c7d))
* **api:** add spec.fileDestinations ([#2654](https://github.com/defilantech/LLMKube/issues/2654)) ([#2663](https://github.com/defilantech/LLMKube/issues/2663)) ([e8e5c81](https://github.com/defilantech/LLMKube/commit/e8e5c81fda6b2ba16cb2fad33d4ef5362e4f066d))
* **controller:** add namespace-scoped watch with per-namespace RBAC ([#2638](https://github.com/defilantech/LLMKube/issues/2638)) ([7aa8098](https://github.com/defilantech/LLMKube/commit/7aa80981eebb8b5b4df564458587c315cb5d3010))
* force a chosen ModelPool member resident with spec.activeMember and llmkube pool swap ([#2667](https://github.com/defilantech/LLMKube/issues/2667)) ([dc778e1](https://github.com/defilantech/LLMKube/commit/dc778e1d2738973418228efbaf0b013b187cdb6a))
* **modelpool:** keep stopped members' images pulled with keepImagesPulled ([#2664](https://github.com/defilantech/LLMKube/issues/2664)) ([2b2b154](https://github.com/defilantech/LLMKube/commit/2b2b154cd582f6b856f9a60e72c30c8680b17202))
* report a serving Metal engine whose Model memoryBudget is lowered below its charge ([#2674](https://github.com/defilantech/LLMKube/issues/2674)) ([853ce72](https://github.com/defilantech/LLMKube/commit/853ce72daa9950a40c1d3541c5ed653bbbed63db))


### Bug Fixes

* **cli:** keep the controller's local-source copies in cache clear --orphaned ([#2649](https://github.com/defilantech/LLMKube/issues/2649)) ([b152cf8](https://github.com/defilantech/LLMKube/commit/b152cf80310c4cf74d1498d4b587df5e91e0a261))
* **router:** hold a pooled request until the member's Service routes ([#2653](https://github.com/defilantech/LLMKube/issues/2653)) ([23baf39](https://github.com/defilantech/LLMKube/commit/23baf39fd5bce7007c9de7744f7ad3a6098358ca))
* **router:** measure latency metrics to the forwarded body, not response headers ([#2678](https://github.com/defilantech/LLMKube/issues/2678)) ([2bd89b5](https://github.com/defilantech/LLMKube/commit/2bd89b59d24535c44de329e2423f7cb37295ce17))
* **router:** skip swapDelay when re-holding a refused dispatch ([#2670](https://github.com/defilantech/LLMKube/issues/2670)) ([832d0b7](https://github.com/defilantech/LLMKube/commit/832d0b7e0d0c07b80193b808851b8e4ce96b6370))


### Documentation

* clarify poolActivation swapDelay and a guide sentence ([#2671](https://github.com/defilantech/LLMKube/issues/2671)) ([7496311](https://github.com/defilantech/LLMKube/commit/7496311cbd4c0bd7f103640551ca5a022ce1b9e3))
* describe InsufficientMemory on a serving engine ([#2600](https://github.com/defilantech/LLMKube/issues/2600)) ([cd3d411](https://github.com/defilantech/LLMKube/commit/cd3d411a2e541b0885c45b3911c47f8bc6c3504a))
* refresh ROADMAP.md for v0.10.19 ([#2486](https://github.com/defilantech/LLMKube/issues/2486)) ([32c951d](https://github.com/defilantech/LLMKube/commit/32c951d45c1c1d7d3893fe2c4a922edb66c73713))

## [0.11.1](https://github.com/defilantech/LLMKube/compare/v0.11.0...v0.11.1) (2026-12-07)


### Features

* **api:** let runtimeCache take a user mount path ([#2639](https://github.com/defilantech/LLMKube/issues/2639)) ([367c288](https://github.com/defilantech/LLMKube/commit/367c28802be51b673dfbbc6452f52caba6e30518))


### Bug Fixes

* **api:** close the runtimeCache mountPath backstop behind CEL ([#2652](https://github.com/defilantech/LLMKube/issues/2652)) ([06f1d95](https://github.com/defilantech/LLMKube/commit/06f1d95f74c6441eee126d66ff2bcc7951476015))
* **check-agents-md:** skip references into git-ignored entries ([#2643](https://github.com/defilantech/LLMKube/issues/2643)) ([027753f](https://github.com/defilantech/LLMKube/commit/027753ff5ca887e488a86988edf4304f0e3b81db))
* **release:** check the third-party license tree on every PR and ship Go's license ([#2650](https://github.com/defilantech/LLMKube/issues/2650)) ([5f453c0](https://github.com/defilantech/LLMKube/commit/5f453c00d88fccf3439bbdbf63a94ff20498ae6e))


### Documentation

* **model:** correct two npu sentences in the Intel quickstart ([#2644](https://github.com/defilantech/LLMKube/issues/2644)) ([550ce70](https://github.com/defilantech/LLMKube/commit/550ce704e298a1d704c58070be1b96c667c77bf9))

## [0.11.0](https://github.com/defilantech/LLMKube/compare/v0.10.19...v0.11.0) (2026-12-04)


### ⚠ BREAKING CHANGES

* use model metadata for embedding pooling ([#2549](https://github.com/defilantech/LLMKube/issues/2549))
* move Foreman to its own repository, Meitheal; see https://llmkube.com/docs/foreman to migrate

### Features

* add reclaim-down swap policy to release an idle pool's slot ([#2540](https://github.com/defilantech/LLMKube/issues/2540)) ([33111f6](https://github.com/defilantech/LLMKube/commit/33111f6d728f40a26efea425378c8e8577fd7ee7))
* **agent:** serve one hailo:// InferenceService per host; a second one is refused with the new DeviceInUse reason (fixes [#2523](https://github.com/defilantech/LLMKube/issues/2523)) ([f60d2b7](https://github.com/defilantech/LLMKube/commit/f60d2b744641b84c8daf70de71e80379ecffe744))
* **api:** add spec.schedulerName to place inference Pods on a named scheduler ([#2588](https://github.com/defilantech/LLMKube/issues/2588)) ([a3492e1](https://github.com/defilantech/LLMKube/commit/a3492e1a09d63e8503cb316fc41239ddc4247a4e))
* **cli:** add --context to llmkube metal remove ([f60d2b7](https://github.com/defilantech/LLMKube/commit/f60d2b744641b84c8daf70de71e80379ecffe744))
* **cli:** run metal join and leave on Linux hosts ([#2583](https://github.com/defilantech/LLMKube/issues/2583)) ([38fc328](https://github.com/defilantech/LLMKube/commit/38fc328d075f7c8686c9b46b6f89bd195a74e9ea))
* **controller:** add --model-downloader=shell|go for model staging ([#2632](https://github.com/defilantech/LLMKube/issues/2632)) ([31a025c](https://github.com/defilantech/LLMKube/commit/31a025cf4ee2385514672992229daeebf1c0aeb7))
* default embedding pooling to last when the GGUF records no pooling type ([#2608](https://github.com/defilantech/LLMKube/issues/2608)) ([b3a2972](https://github.com/defilantech/LLMKube/commit/b3a297202a5a2b40566ddd377baa5a80161f0dab))
* keep vLLM and SGLang compile caches on the model cache across pod restarts ([#2571](https://github.com/defilantech/LLMKube/issues/2571)) ([2323285](https://github.com/defilantech/LLMKube/commit/23232856e6a337091ba02754f0d57750042bcd47))
* **metal-agent:** serve and size hailo:// Model sources through hailo-ollama ([#2584](https://github.com/defilantech/LLMKube/issues/2584)) ([13a10f5](https://github.com/defilantech/LLMKube/commit/13a10f5673cf59d50e92e89e47029a9d29fefad6))
* **model:** add an npu accelerator for Intel NPUs ([#2633](https://github.com/defilantech/LLMKube/issues/2633)) ([01be509](https://github.com/defilantech/LLMKube/commit/01be509646a602c8ca639d5f4505833e90d8f314))
* **model:** add spec.reclaimPolicy to remove cached files on Model delete ([#2613](https://github.com/defilantech/LLMKube/issues/2613)) ([be8ddce](https://github.com/defilantech/LLMKube/commit/be8ddce148b55b63453702c8e22c6ac699477a98))
* **modelfetch:** add multi-file staging and the verify/cache-prep helper modes ([#2624](https://github.com/defilantech/LLMKube/issues/2624)) ([c6a400e](https://github.com/defilantech/LLMKube/commit/c6a400e56d4d99204b13733d26036f333cdf70b9))
* **modelfetch:** add the single-file fetch engine behind /manager fetch ([#2621](https://github.com/defilantech/LLMKube/issues/2621)) ([de7de77](https://github.com/defilantech/LLMKube/commit/de7de770b8c7c5c84e8fa40c0a0054fcc49e1dd6))
* **modelpool:** add spec.swapDelay to hold cross-model swaps ([#2637](https://github.com/defilantech/LLMKube/issues/2637)) ([befaf90](https://github.com/defilantech/LLMKube/commit/befaf9082565ba57cdec83eb8848731754f9c635))
* **modelrouter:** add backendModelID to choose the upstream model id ([#2614](https://github.com/defilantech/LLMKube/issues/2614)) ([5a6c281](https://github.com/defilantech/LLMKube/commit/5a6c281253bf32024f7ebc5c874c74b2ba4d16a5))
* move Foreman to its own repository, Meitheal; see https://llmkube.com/docs/foreman to migrate ([9624317](https://github.com/defilantech/LLMKube/commit/9624317619ecf442339c66deead124f6f03b1c2c))
* **multinode:** flush the page cache and guard MemFree while members serve ([#2570](https://github.com/defilantech/LLMKube/issues/2570)) ([795924e](https://github.com/defilantech/LLMKube/commit/795924e973f8d66b86ce7483bb36d560f41a43eb))
* **release:** ship the metal-agent for linux/arm64 and linux/amd64 ([#2582](https://github.com/defilantech/LLMKube/issues/2582)) ([7450243](https://github.com/defilantech/LLMKube/commit/74502436cc4bc833e978da37d1563de4f8a75aab))
* run runtime tensorfold in-cluster on GPU nodes ([#2612](https://github.com/defilantech/LLMKube/issues/2612)) ([ea68da8](https://github.com/defilantech/LLMKube/commit/ea68da8d2379ab0d57ddff03b42fc8cdfe783b02))


### Bug Fixes

* **agent:** charge an adopted engine the current estimate and clear its over-budget report ([#2595](https://github.com/defilantech/LLMKube/issues/2595)) ([60201d7](https://github.com/defilantech/LLMKube/commit/60201d74f84baf6e57cfefb1a4bbefc91f3e2ff4))
* **cli:** llmkube metal join on Linux fails on a failed systemctl --user stop instead of leaving the old agent running, and finds its unit directory when the user's home has a space ([f60d2b7](https://github.com/defilantech/LLMKube/commit/f60d2b744641b84c8daf70de71e80379ecffe744))
* **cli:** llmkube metal leave on Linux leaves the kubeconfig and token of a unit it did not write, refuses when it cannot read a running agent's environment, cleans up a joined unit with no --state-dir from the XDG_DATA_HOME the unit sets, and says what it left in place when it stops short after disable --now ([f60d2b7](https://github.com/defilantech/LLMKube/commit/f60d2b744641b84c8daf70de71e80379ecffe744))
* **controller:** don't let a crash-looping replica hold a waitForIdle rollout ([#2592](https://github.com/defilantech/LLMKube/issues/2592)) ([1737e4e](https://github.com/defilantech/LLMKube/commit/1737e4e941b45e2d17db5c016f345b7350b25ab1))
* **controller:** record the GGUF pooling type of a Model that went Ready before the field existed ([#2642](https://github.com/defilantech/LLMKube/issues/2642)) ([1992d0d](https://github.com/defilantech/LLMKube/commit/1992d0d2763e02352d4e5a3bd8c33304ce541212))
* **metal:** apply ropeScaling, priority, evictionProtection and replicas edits on Metal ([#2545](https://github.com/defilantech/LLMKube/issues/2545)) ([20c001e](https://github.com/defilantech/LLMKube/commit/20c001e214a671a869644aab5e8d8911c37b867b))
* **modelpool:** hold a re-activated member until its own terminating Pod is gone ([#2607](https://github.com/defilantech/LLMKube/issues/2607)) ([11ebd30](https://github.com/defilantech/LLMKube/commit/11ebd3017e060543c24b49a98c014e3634f1df11))
* **router:** hold requests for a ModelPool member drained inside the resident-resync window ([#2589](https://github.com/defilantech/LLMKube/issues/2589)) ([956a9f9](https://github.com/defilantech/LLMKube/commit/956a9f992f0a75e471982d7169c4e5b33c30c150))
* **router:** send an Ollama backend the tag its agent serves ([#2586](https://github.com/defilantech/LLMKube/issues/2586)) ([#2599](https://github.com/defilantech/LLMKube/issues/2599)) ([a04ac18](https://github.com/defilantech/LLMKube/commit/a04ac181e330c69fd90de0714bfc5f48706ab58b))
* use model metadata for embedding pooling ([#2549](https://github.com/defilantech/LLMKube/issues/2549)) ([943755c](https://github.com/defilantech/LLMKube/commit/943755c383dc5ab80b7a93663d6f948a098e385e))


### Documentation

* **guides:** split the Linux host agent guide into a generic page and a Hailo-10H page; note cloud-init rewriting /etc/hosts ([f60d2b7](https://github.com/defilantech/LLMKube/commit/f60d2b744641b84c8daf70de71e80379ecffe744))
* **metal-agent:** describe runtime platforms by LLMKube integration ([#2606](https://github.com/defilantech/LLMKube/issues/2606)) ([7fb13ed](https://github.com/defilantech/LLMKube/commit/7fb13ed18a0fc28f5e2a6ef95ac42a9819ee7514))
* **multinode:** follow-ups to the memory guard review ([#2601](https://github.com/defilantech/LLMKube/issues/2601)) ([b62fc2c](https://github.com/defilantech/LLMKube/commit/b62fc2c08444570780643ff86142d13af6662fd1))
* point the three-Spark ring lab at spec.multiNode.memory and use placeholder host names ([#2598](https://github.com/defilantech/LLMKube/issues/2598)) ([93f843f](https://github.com/defilantech/LLMKube/commit/93f843fbde798930b1987bbe5fcd296ff1e1c763))

## [0.10.19](https://github.com/defilantech/LLMKube/compare/v0.10.18...v0.10.19) (2026-11-18)


### Features

* **agent:** report Linux host capacity on the MetalNode ([#2541](https://github.com/defilantech/LLMKube/issues/2541)) ([2a28f21](https://github.com/defilantech/LLMKube/commit/2a28f217a944068ab3d02783401c6cde21ae0f50))
* **cli:** metal token create names its target cluster and warns on a loopback server or a shared namespace ([#2555](https://github.com/defilantech/LLMKube/issues/2555)) ([4b6c2e2](https://github.com/defilantech/LLMKube/commit/4b6c2e2037527032f2ff18df1cb691ac07a259f1))
* export InferenceService concurrency limit, context length, GPUs and config; allow parallelSlots above 64 for vLLM ([#2576](https://github.com/defilantech/LLMKube/issues/2576)) ([ffbdf4f](https://github.com/defilantech/LLMKube/commit/ffbdf4fe27a187e65db316f727c7ff80a7b03b41))
* **metal-agent:** start on Linux hosts, experimentally ([#2542](https://github.com/defilantech/LLMKube/issues/2542)) ([c5740dc](https://github.com/defilantech/LLMKube/commit/c5740dcf73d27144b28fc124d2ed262c370392a0))
* **metal:** check free disk space before a model download and report the model store size ([#2548](https://github.com/defilantech/LLMKube/issues/2548)) ([3ddfdc1](https://github.com/defilantech/LLMKube/commit/3ddfdc1ca1f7c5a5f602ae3bb32f3f5e56bb9135))
* **metal:** report controller and agent version skew ([#2547](https://github.com/defilantech/LLMKube/issues/2547)) ([c240496](https://github.com/defilantech/LLMKube/commit/c240496b6c9207f3e1fcd4e7d87368f62efb8a12))
* **router:** add spec.backendSelector to ModelRouter ([#2572](https://github.com/defilantech/LLMKube/issues/2572)) ([f07134c](https://github.com/defilantech/LLMKube/commit/f07134c7b963a946ddf7c5ab6f0685c5f9d38f21))
* **router:** forward other POST /v1 paths to the model the request names ([#2544](https://github.com/defilantech/LLMKube/issues/2544)) ([0b9babc](https://github.com/defilantech/LLMKube/commit/0b9babc28057d0288324392e4b36e860c42ac5a4))
* **router:** label per-endpoint metrics with pod and node, and count session bindings created ([#2574](https://github.com/defilantech/LLMKube/issues/2574)) ([79149ea](https://github.com/defilantech/LLMKube/commit/79149ea1632a2e56ae5bee891bffca6032b4bd5b))
* **router:** per-pod KV, slot-utilization, running and waiting histograms, with a failed-scrape counter ([#2575](https://github.com/defilantech/LLMKube/issues/2575)) ([5952b32](https://github.com/defilantech/LLMKube/commit/5952b3271934f7f12c0dbd1685830d5163384e93))
* ship third-party license and NOTICE files with release archives and images ([#2568](https://github.com/defilantech/LLMKube/issues/2568)) ([2ac4c44](https://github.com/defilantech/LLMKube/commit/2ac4c4476355f2ab3e246654ec7fd8222206a1bf))


### Bug Fixes

* **cli:** metal token create follow-ups from the [#2236](https://github.com/defilantech/LLMKube/issues/2236) review ([#2355](https://github.com/defilantech/LLMKube/issues/2355)) ([61ba31b](https://github.com/defilantech/LLMKube/commit/61ba31b6e9b89516e95ffefa473d5e19c74469c6))
* **controller:** keep a Metal agent's refusal over a stale slice heartbeat ([#2556](https://github.com/defilantech/LLMKube/issues/2556)) ([6442fd5](https://github.com/defilantech/LLMKube/commit/6442fd541f553c02b029d72aefc4740bee938306))
* **controller:** roll past a waitForIdle service whose pod is crash-looping ([#2557](https://github.com/defilantech/LLMKube/issues/2557)) ([d64655f](https://github.com/defilantech/LLMKube/commit/d64655fe695d5cdbb1b714e39d65820c00bec861))
* **metal:** keep the engine while its Model is deleted and re-created ([#2546](https://github.com/defilantech/LLMKube/issues/2546)) ([b33a3e5](https://github.com/defilantech/LLMKube/commit/b33a3e5b6ffc5649d5db00b58971d38486c21b11))
* **metal:** route the Mac client proxy by the model a request names ([#2543](https://github.com/defilantech/LLMKube/issues/2543)) ([7eda9a7](https://github.com/defilantech/LLMKube/commit/7eda9a74fc2d665ac3253cc5a024de871ba9d1f7))
* **metal:** size a downloaded hybrid GGUF from its file's header ([#2551](https://github.com/defilantech/LLMKube/issues/2551)) ([30aad65](https://github.com/defilantech/LLMKube/commit/30aad65489cac27df8091b6b569666c0889bf882))
* **model:** record the GGUF layer layout on the Model status ([#2559](https://github.com/defilantech/LLMKube/issues/2559)) ([e58aaa4](https://github.com/defilantech/LLMKube/commit/e58aaa450ccc88e72367a162a0f4b5dc586f0044))
* use a memory-conscious default context for Llama 3.1 8B ([#2461](https://github.com/defilantech/LLMKube/issues/2461)) ([3f91c65](https://github.com/defilantech/LLMKube/commit/3f91c65cd7a9e2ca9d35eeb52bd239a31ae09acc))


### Documentation

* restore the standard Apache 2.0 wording in LICENSE clause 9 ([#2563](https://github.com/defilantech/LLMKube/issues/2563)) ([e18be27](https://github.com/defilantech/LLMKube/commit/e18be27d326d8c7b2d093392993b239120570eed))

## [0.10.18](https://github.com/defilantech/LLMKube/compare/v0.10.17...v0.10.18) (2026-11-14)


### Features

* **agent:** read host memory from /proc and cgroup v2 on Linux ([#2531](https://github.com/defilantech/LLMKube/issues/2531)) ([b2f1fe1](https://github.com/defilantech/LLMKube/commit/b2f1fe1a62cd0d7459e6da2dd9bbc1c44f503694))
* **chart:** add relabelings and metricRelabelings to the PodMonitors ([#2467](https://github.com/defilantech/LLMKube/issues/2467)) ([d0ae4f3](https://github.com/defilantech/LLMKube/commit/d0ae4f35b1b75c6146f93cd34effae4a09196811))
* **inferenceservice:** per-service size for the model cache ([#2469](https://github.com/defilantech/LLMKube/issues/2469)) ([ec18285](https://github.com/defilantech/LLMKube/commit/ec182857747916b6a7216c3fd2bafb486aa8ab36))
* **metal-agent:** default the model store and state dir under XDG_DATA_HOME off macOS ([#2528](https://github.com/defilantech/LLMKube/issues/2528)) ([883e1f8](https://github.com/defilantech/LLMKube/commit/883e1f8134acf718d9644c2c7f139bbe334044c5))
* **metal-agent:** start without llama-server when --runtime selects another engine ([#2529](https://github.com/defilantech/LLMKube/issues/2529)) ([4f7bb4b](https://github.com/defilantech/LLMKube/commit/4f7bb4bd14f23a361a0880bb7f908fe9a59cc4ea))
* **metal-relay:** preserve client source IP through the relay ([#2483](https://github.com/defilantech/LLMKube/issues/2483)) ([3892c27](https://github.com/defilantech/LLMKube/commit/3892c277e229729309405b76d066383c54320219))
* **multinode:** drop the page cache and set vm sysctls on each member before boot ([#2527](https://github.com/defilantech/LLMKube/issues/2527)) ([e012e2e](https://github.com/defilantech/LLMKube/commit/e012e2e0033e363e68b156c257bb5ec74cf1802b))
* **router:** gate router readiness on required local listeners ([#2468](https://github.com/defilantech/LLMKube/issues/2468)) ([033ca80](https://github.com/defilantech/LLMKube/commit/033ca80d181c45f215080679c444848266850e47))


### Bug Fixes

* avoid stale namespace reads in quota admission ([#2471](https://github.com/defilantech/LLMKube/issues/2471)) ([12af4c4](https://github.com/defilantech/LLMKube/commit/12af4c4da28300b5281e3d590c896ef0ef1cf99d))
* **catalog:** correct llama-3.3-70b default context (fixes [#2477](https://github.com/defilantech/LLMKube/issues/2477)) ([#2484](https://github.com/defilantech/LLMKube/issues/2484)) ([2c1dd79](https://github.com/defilantech/LLMKube/commit/2c1dd79d8185287a8bb07a22028b1f80a39bb618))
* **cli:** default qwen-2.5-14b to a 16K context within its trained 32K ([#2478](https://github.com/defilantech/LLMKube/issues/2478)) ([0dc14c2](https://github.com/defilantech/LLMKube/commit/0dc14c292114d4742c1e6b073150204ec262872d))
* **config:** install the FederatedCluster CRD with kustomize ([#2515](https://github.com/defilantech/LLMKube/issues/2515)) ([071c1ab](https://github.com/defilantech/LLMKube/commit/071c1ab47c31161fae5ce6218c4704afc209b4f0))
* **controller:** provision no model cache PVC for a Metal InferenceService ([#2513](https://github.com/defilantech/LLMKube/issues/2513)) ([896ee03](https://github.com/defilantech/LLMKube/commit/896ee03736273554ca564cd45ff7e582ffd75d96))
* default qwen-2.5-coder-7b to its trained 32,768-token context ([#2497](https://github.com/defilantech/LLMKube/issues/2497)) ([c2bdde2](https://github.com/defilantech/LLMKube/commit/c2bdde20fae89bb6b05fd7a95a9ba488090073b8))
* keep the requested pool member from losing the slot to another member ([#2536](https://github.com/defilantech/LLMKube/issues/2536)) ([c9f2dfb](https://github.com/defilantech/LLMKube/commit/c9f2dfb5655a9dda045c53ca8a8a8838694380f7))
* **metal-agent:** stop pointing EndpointSlice endpoints at a Pod that does not exist ([#2537](https://github.com/defilantech/LLMKube/issues/2537)) ([375340c](https://github.com/defilantech/LLMKube/commit/375340c911f7770ba0e5e2c1fa1964ffef200c18))
* **metal:** charge the KV cache for local GGUFs, counting only the layers that hold one ([#2496](https://github.com/defilantech/LLMKube/issues/2496)) ([4fc227e](https://github.com/defilantech/LLMKube/commit/4fc227efe51973aff0e2611e5b0c1c81373cc1bd))
* **metal:** report failed starts and act on engine exits at once ([#2436](https://github.com/defilantech/LLMKube/issues/2436)) ([fa154fc](https://github.com/defilantech/LLMKube/commit/fa154fc416c5dfdd9ee333146e622c5fd44d31df))
* **multinode:** cap memory sysctls in the controller and document the prep's limits ([#2538](https://github.com/defilantech/LLMKube/issues/2538)) ([79abe4d](https://github.com/defilantech/LLMKube/commit/79abe4d669032b4f5e35767f4fd92161a4646e33))
* preserve unhealthy running engines during adoption ([#2462](https://github.com/defilantech/LLMKube/issues/2462)) ([1c0b05f](https://github.com/defilantech/LLMKube/commit/1c0b05ff952b9a1d7642bd6b3380599031567891))
* show the first deploy's download and stop the Model claiming a cached copy ([#2532](https://github.com/defilantech/LLMKube/issues/2532)) ([c7ec64a](https://github.com/defilantech/LLMKube/commit/c7ec64ab1c168cb657a7f1f3b4e283dd720d6920))
* warn about unmatched model file patterns ([#2472](https://github.com/defilantech/LLMKube/issues/2472)) ([fb75656](https://github.com/defilantech/LLMKube/commit/fb756566b7f0a13ce0d75de3006d05adbd7422b8))


### Documentation

* document the defilan-agent workflow for agent pull requests ([#2506](https://github.com/defilantech/LLMKube/issues/2506)) ([0fdda4c](https://github.com/defilantech/LLMKube/commit/0fdda4cddf50298bb081330d158f107486da7a2c))
* say which checks the merge queue requires ([#2510](https://github.com/defilantech/LLMKube/issues/2510)) ([40259fd](https://github.com/defilantech/LLMKube/commit/40259fd8caf671aa6402a27682cec36a4d668c3b))
* **site:** fix the broken pages the link check found, and run the check in CI ([#2503](https://github.com/defilantech/LLMKube/issues/2503)) ([2b03f2f](https://github.com/defilantech/LLMKube/commit/2b03f2fa31a8c6447f5a48cbbd7d444f6d8b6110))
* **site:** link the install page to the site pages that replaced its GitHub copies ([#2505](https://github.com/defilantech/LLMKube/issues/2505)) ([4cb0d68](https://github.com/defilantech/LLMKube/commit/4cb0d681b6dcd5efdd16460a4c12060aba051ca4))
* **site:** move "Install in 5 minutes" here and add a Mac path ([#2501](https://github.com/defilantech/LLMKube/issues/2501)) ([95893c6](https://github.com/defilantech/LLMKube/commit/95893c663fe8470374a26d36ed5cbe966af7c147))
* **site:** publish the one-Mac quickstart on llmkube.com ([#2502](https://github.com/defilantech/LLMKube/issues/2502)) ([8643f2b](https://github.com/defilantech/LLMKube/commit/8643f2b883505453cee5484becc7f002e1a06fa9))
* **site:** replace the docs placeholders with ported and generated pages ([#2504](https://github.com/defilantech/LLMKube/issues/2504)) ([b942257](https://github.com/defilantech/LLMKube/commit/b942257c3ef1a0a7e34f0f208cd813b00f008f3d))
* **site:** run the one-Mac quickstart on Apple's container cluster ([#2512](https://github.com/defilantech/LLMKube/issues/2512)) ([401bda4](https://github.com/defilantech/LLMKube/commit/401bda44deb14da3e4aff96da7c64cc592a53a0a))

## [0.10.17](https://github.com/defilantech/LLMKube/compare/v0.10.16...v0.10.17) (2026-11-06)


### Features

* add OCI registry publishing for model prefetch ([#2324](https://github.com/defilantech/LLMKube/issues/2324)) ([bfd5622](https://github.com/defilantech/LLMKube/commit/bfd5622ffc4951770ef5fe4bd53c15d89f40c3b1))
* **cli:** support runtime-aware model catalog entries ([#2360](https://github.com/defilantech/LLMKube/issues/2360)) ([9fb7206](https://github.com/defilantech/LLMKube/commit/9fb7206a7e45c08883f9b167dcc456c9345a825e))
* **metal:** join passes agent flags, keeps them on a re-join, and checks the Mac before it spends the string ([#2433](https://github.com/defilantech/LLMKube/issues/2433)) ([704696a](https://github.com/defilantech/LLMKube/commit/704696a5fd795f9e33d622cfb93102e2bc340cec))
* **metal:** say when macOS Local Network access may be blocking the API server ([#2437](https://github.com/defilantech/LLMKube/issues/2437)) ([8cd015b](https://github.com/defilantech/LLMKube/commit/8cd015bcaa35b70c9554fb45a8b2b13a641aa011))
* **model:** expand spec.files globs from a listing pod, so the controller needs no egress ([#2453](https://github.com/defilantech/LLMKube/issues/2453)) ([cf9daa5](https://github.com/defilantech/LLMKube/commit/cf9daa5b3110e99ce86d97acc75d7b03f781d57c))
* **models:** support staging files from multiple repositories ([#2316](https://github.com/defilantech/LLMKube/issues/2316)) ([fa4c273](https://github.com/defilantech/LLMKube/commit/fa4c2731f88b3d0e142fa94e04784ab1652f4f74))
* **model:** stage spec.files concurrently with spec.downloadConcurrency ([#2371](https://github.com/defilantech/LLMKube/issues/2371)) ([f04c9ca](https://github.com/defilantech/LLMKube/commit/f04c9ca529ff892d85ae46c0b241e926dee3a41f))
* **router:** name the router-proxy Service with spec.proxy.serviceName ([#2374](https://github.com/defilantech/LLMKube/issues/2374)) ([30a1d77](https://github.com/defilantech/LLMKube/commit/30a1d7707563089d86e67af57b5283db2924f2cd))
* **router:** prefix affinity for ModelRouter LoadAware backends ([#2447](https://github.com/defilantech/LLMKube/issues/2447)) ([a1fab9c](https://github.com/defilantech/LLMKube/commit/a1fab9cd409c5048037749559ac71bd626f39aba))


### Bug Fixes

* **chart:** page InferenceAdmissionStalled on vLLM and SGLang only without progress ([#2465](https://github.com/defilantech/LLMKube/issues/2465)) ([8d13568](https://github.com/defilantech/LLMKube/commit/8d13568535e532cb40f2aa81e1227ecacef56142))
* **chart:** print the Blackwell platform floors only when asked ([#2430](https://github.com/defilantech/LLMKube/issues/2430)) ([0c15420](https://github.com/defilantech/LLMKube/commit/0c15420aeccb27b5232da128e229e087cb1f07b3))
* **cli:** deploy leaves the image to the operator and picks the --gpu accelerator from the cluster ([#2429](https://github.com/defilantech/LLMKube/issues/2429)) ([b53e180](https://github.com/defilantech/LLMKube/commit/b53e180ba0493b83417682c53d1a056301cba84d))
* **cli:** never write an insecure fleet edge kubeconfig unasked ([#2431](https://github.com/defilantech/LLMKube/issues/2431)) ([0f4fa2b](https://github.com/defilantech/LLMKube/commit/0f4fa2b3ac96e47222fd83e4f0b79d7cf5b82989))
* **deps:** bump klauspost/compress to v1.20.3 for GO-2026-6865 ([#2466](https://github.com/defilantech/LLMKube/issues/2466)) ([e0c6c17](https://github.com/defilantech/LLMKube/commit/e0c6c1746941241a052a81072d51eeab9470650c))
* **gguf:** reject nested metadata arrays and cap array preallocation ([#2445](https://github.com/defilantech/LLMKube/issues/2445)) ([7e99868](https://github.com/defilantech/LLMKube/commit/7e998683a473d55155e49a452c1711801a05ea1c))
* **metal:** keep the agent serving through API server outages ([#2434](https://github.com/defilantech/LLMKube/issues/2434)) ([fc255f1](https://github.com/defilantech/LLMKube/commit/fc255f111437feb8b5a70c303427820180209097))
* **metal:** register the address the MetalNode dial-back verified ([#2432](https://github.com/defilantech/LLMKube/issues/2432)) ([4a605a2](https://github.com/defilantech/LLMKube/commit/4a605a22888eaf6ae258aa47f416ba7cc8bdd945))
* **metal:** size linked model files by what the links point to ([#2444](https://github.com/defilantech/LLMKube/issues/2444)) ([4e06dfb](https://github.com/defilantech/LLMKube/commit/4e06dfb979a3984cccd0b016de5e8ff96a4fde2e))
* **metal:** stop the engines on brew uninstall --zap ([#2435](https://github.com/defilantech/LLMKube/issues/2435)) ([6640f44](https://github.com/defilantech/LLMKube/commit/6640f44aa5216151faf90460fafe428ac6d14578))
* **model:** keep the serial downloader so an upgrade doesn't restart serving pods ([#2463](https://github.com/defilantech/LLMKube/issues/2463)) ([912dce7](https://github.com/defilantech/LLMKube/commit/912dce740db3a1e5cd3610161a5e8079bd477690))
* **modelpool:** hold router activations for every invalid-members reason ([#2373](https://github.com/defilantech/LLMKube/issues/2373)) ([81af45b](https://github.com/defilantech/LLMKube/commit/81af45b603adc9168a70eb39a102b7cb04ca1f0d))
* **prefetch:** run prefetched pods in the prefetch Job's group, and report unreadable files ([#2452](https://github.com/defilantech/LLMKube/issues/2452)) ([bf3e8c5](https://github.com/defilantech/LLMKube/commit/bf3e8c5661f350e6bae00758ac16397da88c165e))
* **router:** count unserved requests and quarantine endpoints whose load polls fail ([#2440](https://github.com/defilantech/LLMKube/issues/2440)) ([cec3b18](https://github.com/defilantech/LLMKube/commit/cec3b187f3acab7eb0455b077d4e839f716d57dd))
* **router:** export router-proxy spans over OTLP ([#2423](https://github.com/defilantech/LLMKube/issues/2423)) ([6c0ee67](https://github.com/defilantech/LLMKube/commit/6c0ee674fcd53adff46eeaf77a298a3e2b5f9f78))
* **router:** label every proxy metric with the router's name ([#2456](https://github.com/defilantech/LLMKube/issues/2456)) ([1185be2](https://github.com/defilantech/LLMKube/commit/1185be22d637a08f159c98dae0495b1ddc190a8b))
* **router:** refuse detector and hybrid classification modes on the Proxy data plane ([#2424](https://github.com/defilantech/LLMKube/issues/2424)) ([d6d19f1](https://github.com/defilantech/LLMKube/commit/d6d19f18fa69fee279b9e9f4d29f7fb4c941af95))


### Performance Improvements

* **model:** poll staging downloads in tenths of a second ([#2394](https://github.com/defilantech/LLMKube/issues/2394)) ([a8b91ef](https://github.com/defilantech/LLMKube/commit/a8b91efecd14c3aaef15e082faa4dd4b32421c88))


### Documentation

* make the README and entry-point docs match the code ([#2426](https://github.com/defilantech/LLMKube/issues/2426)) ([6c9b91c](https://github.com/defilantech/LLMKube/commit/6c9b91c66ed43906720436cb0a517c27e8fbd31b))
* **metal:** put the brew and join path first in the macOS docs and state the Mac's limits ([#2428](https://github.com/defilantech/LLMKube/issues/2428)) ([be4834f](https://github.com/defilantech/LLMKube/commit/be4834f4272ca27a7501cb60d1c8da8800953754))

## [0.10.16](https://github.com/defilantech/LLMKube/compare/v0.10.15...v0.10.16) (2026-11-02)


### Features

* **modelpool:** report a member scaled up by a field manager outside LLMKube ([#2356](https://github.com/defilantech/LLMKube/issues/2356)) ([16446a2](https://github.com/defilantech/LLMKube/commit/16446a294430c4d1d00ce52fb645c6d951508c68))
* **observability:** alert when an InferenceService or Model spec change goes unreconciled ([#2346](https://github.com/defilantech/LLMKube/issues/2346)) ([87bdb35](https://github.com/defilantech/LLMKube/commit/87bdb357ebe527d69e22a3bc3cb2777d1b7e0174))


### Bug Fixes

* **agent:** proxy in full duplex so a streamed completion over HTTP/1.1 is not cut ([#2358](https://github.com/defilantech/LLMKube/issues/2358)) ([6de423b](https://github.com/defilantech/LLMKube/commit/6de423b4ba1a6a4f5db1084fc4c7da03101db811))
* **chart:** pass an explicit zero to disable the watch canary and reconcile deadline ([#2352](https://github.com/defilantech/LLMKube/issues/2352)) ([d1b230c](https://github.com/defilantech/LLMKube/commit/d1b230c4d0f6b6c4456a7e403f9cbc5493d854b4))
* **metal:** MetalNode verifier follow-ups from the [#2235](https://github.com/defilantech/LLMKube/issues/2235) review ([#2345](https://github.com/defilantech/LLMKube/issues/2345)) ([4d2a83a](https://github.com/defilantech/LLMKube/commit/4d2a83a14d9524b88064712ddc2b617d9a1bb755))
* **metal:** withdraw a MetalNode Reachable result when a spec edit changes the check ([#2359](https://github.com/defilantech/LLMKube/issues/2359)) ([5ecbe3e](https://github.com/defilantech/LLMKube/commit/5ecbe3e717607737b914e28de451241519600eeb))
* reject autoscaled ModelPool members ([#2323](https://github.com/defilantech/LLMKube/issues/2323)) ([7a15843](https://github.com/defilantech/LLMKube/commit/7a158438256c8e964651284976b2075a8abc3300))
* **router:** evict idle budget keys and cap team keys (fixes [#2337](https://github.com/defilantech/LLMKube/issues/2337)) ([265ed80](https://github.com/defilantech/LLMKube/commit/265ed80ee760391fbcf1c5582a446e08d560c853))


### Performance Improvements

* **router:** rate-limit the token budget gauge republish ([#2354](https://github.com/defilantech/LLMKube/issues/2354)) ([998623b](https://github.com/defilantech/LLMKube/commit/998623b959c90e6bedbfc3e4ba406ed384cc2ca7))


### Documentation

* clarify transcript retention when cleanup is disabled ([#2347](https://github.com/defilantech/LLMKube/issues/2347)) ([51b59b8](https://github.com/defilantech/LLMKube/commit/51b59b8638c2abc2d1d5e9e25b44643132807dc9))
* **guides:** add a guide for serving vision models with spec.mmproj ([#2344](https://github.com/defilantech/LLMKube/issues/2344)) ([8eab510](https://github.com/defilantech/LLMKube/commit/8eab510eaf4cb75e943593dee6099e78acd58423))
* note Foreman CRD upgrade order ([#2348](https://github.com/defilantech/LLMKube/issues/2348)) ([1b239bf](https://github.com/defilantech/LLMKube/commit/1b239bf86810116782b7e4dfdbbb65df81780f71))
* **runbooks:** read observedGeneration from conditions in the stalled-watch runbook ([#2353](https://github.com/defilantech/LLMKube/issues/2353)) ([e79f900](https://github.com/defilantech/LLMKube/commit/e79f9002597219c82663a52493c95e2ac214a681))
* **security:** document the InferenceService trust model, host-path roots and router budgets ([#2341](https://github.com/defilantech/LLMKube/issues/2341)) ([0ac7589](https://github.com/defilantech/LLMKube/commit/0ac75890b4e9a2698a0f2f570573327213e469ea))
* **upgrade:** router-proxy team budgets now keep only team values active in the budget window, at most 10,000 at once; new values past the cap share a per-budget overflow budget, counted by llmkube_router_budget_team_overflow_total. A team budget's status.budgetUtilization now covers only active values, so it no longer drifts toward zero as idle values accumulate. ([265ed80](https://github.com/defilantech/LLMKube/commit/265ed80ee760391fbcf1c5582a446e08d560c853))

## [0.10.15](https://github.com/defilantech/LLMKube/compare/v0.10.14...v0.10.15) (2026-10-31)


### Features

* **agent:** add --engine-env-passthrough to pass named variables to Metal engines ([6d4fba0](https://github.com/defilantech/LLMKube/commit/6d4fba07e6ba1df175358342090c0c76aacc625d))
* **agent:** give Metal engines an allowlisted environment (fixes [#2314](https://github.com/defilantech/LLMKube/issues/2314)) ([6d4fba0](https://github.com/defilantech/LLMKube/commit/6d4fba07e6ba1df175358342090c0c76aacc625d))
* **foreman:** select the forge provider by name, remote host, or default ([#2292](https://github.com/defilantech/LLMKube/issues/2292)) ([239411a](https://github.com/defilantech/LLMKube/commit/239411a770196124d731c93dff3ec9ad12315879))
* **foreman:** stream in-turn generation progress ([#2313](https://github.com/defilantech/LLMKube/issues/2313)) ([3d57743](https://github.com/defilantech/LLMKube/commit/3d5774378d1a1f005cfeee10eeb61a7fa8bcea75))
* **metal-agent:** read only marked Secrets through sourceSecretRef (fixes [#1956](https://github.com/defilantech/LLMKube/issues/1956)) ([eaecad3](https://github.com/defilantech/LLMKube/commit/eaecad36a16480c753497a9e0317640c106f8d0c))
* **metal:** limit the metal-agent's Service and EndpointSlice writes by admission policy ([#2319](https://github.com/defilantech/LLMKube/issues/2319)) ([a8ea5bf](https://github.com/defilantech/LLMKube/commit/a8ea5bf6d3eb3f1ea7c6582aaf2617e14e2b2491))
* **release:** publish a Homebrew cask for the metal-agent ([#2234](https://github.com/defilantech/LLMKube/issues/2234)) ([1b29497](https://github.com/defilantech/LLMKube/commit/1b294978dc4691dd4ccddc751bb41fad059a5efb))
* **router:** mirror requests to the other backends of a shadow rule (fixes [#2327](https://github.com/defilantech/LLMKube/issues/2327)) ([40266ab](https://github.com/defilantech/LLMKube/commit/40266abf856fe9d8c512772d12dd00e622d42109))


### Bug Fixes

* **agent:** pin the exact powermetrics argument vector in sudoers ([d28c55f](https://github.com/defilantech/LLMKube/commit/d28c55f1b141f161e416fc997ba260c5011109dc))
* **controller:** treat a ModelPool resident removed from spec.members as gone ([#2310](https://github.com/defilantech/LLMKube/issues/2310)) ([87464ad](https://github.com/defilantech/LLMKube/commit/87464ad4e10a345f35665a25cf733a180e229aef))
* **foreman:** bound the Metal engine port read from the agent's EndpointSlice ([#2321](https://github.com/defilantech/LLMKube/issues/2321)) ([75837e3](https://github.com/defilantech/LLMKube/commit/75837e374c7105e2fc446ee8b8e194afba582f63))
* **metal-agent:** re-check a refused InferenceService on a backoff (fixes [#2329](https://github.com/defilantech/LLMKube/issues/2329)) ([6f65b30](https://github.com/defilantech/LLMKube/commit/6f65b307c1e08b1564faa9697b28ac9236cdb1a1))
* **metal-agent:** re-issue an ingress certificate the Mac's clock no longer accepts ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* **metal-agent:** read sourceSecretRef from the Model's namespace ([eaecad3](https://github.com/defilantech/LLMKube/commit/eaecad36a16480c753497a9e0317640c106f8d0c))
* **metal-agent:** retry a start that hit a transient source Secret read error ([5e13d5c](https://github.com/defilantech/LLMKube/commit/5e13d5c34dc5668570afda7e4d1a3289aca4d06d))
* **metal-agent:** retry a transient remote size probe failure without refusing (fixes [#2326](https://github.com/defilantech/LLMKube/issues/2326)) ([5e13d5c](https://github.com/defilantech/LLMKube/commit/5e13d5c34dc5668570afda7e4d1a3289aca4d06d))
* **metal:** bind MetalNode Reachable to the Mac with a UID-named certificate (refs [#2265](https://github.com/defilantech/LLMKube/issues/2265)) ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* **metal:** expire a MetalNode Reachable result no check has renewed (refs [#2265](https://github.com/defilantech/LLMKube/issues/2265)) ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* **metal:** read MetalNode verifier finish times on the controller's clock (refs [#2265](https://github.com/defilantech/LLMKube/issues/2265)) ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* **metal:** trust only the reported certificate in the MetalNode dial-back ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* preserve Foreman audit and transcript records per attempt ([#2311](https://github.com/defilantech/LLMKube/issues/2311)) ([3e838f9](https://github.com/defilantech/LLMKube/commit/3e838f96c255a3ff60a6ffbd2fd744c2346eac94))
* **router:** dispatch only to backends with a rule's required capabilities (fixes [#2328](https://github.com/defilantech/LLMKube/issues/2328)) ([e533192](https://github.com/defilantech/LLMKube/commit/e533192534ab7b9b80e31c47deb73f6beafdafb3))
* **router:** honor the weighted rule strategy on the Proxy data plane (fixes [#2325](https://github.com/defilantech/LLMKube/issues/2325)) ([7b34a43](https://github.com/defilantech/LLMKube/commit/7b34a43456de866b1981df2e30bc9fa92b760b85))


### Documentation

* **upgrade:** apply the updated Foreman CRDs before upgrading the operator, agents, and coder images. If agents are upgraded first, the old AgenticTask schema prunes `status.attempt`, so audit and transcript names silently remain at attempt 0 and retries do not preserve separate records. ([#2311](https://github.com/defilantech/LLMKube/pull/2311))
* **macos:** explain why Login Items lists the agent as Defilan Technologies LLC ([#2307](https://github.com/defilantech/LLMKube/issues/2307)) ([5b5e17e](https://github.com/defilantech/LLMKube/commit/5b5e17e6d770202e75d81de60da972cb0e95648c))
* move Foreman stream guide before references ([#2322](https://github.com/defilantech/LLMKube/issues/2322)) ([d856cb1](https://github.com/defilantech/LLMKube/commit/d856cb1e036005af331ac5aad5beaee3e9847c3b))
* **upgrade:** a MetalNode is Reachable only when the Mac's metal-agent reports an ingress certificate naming its MetalNode. After upgrading the controller, every Mac shows Reachable=False with reason AgentUpgradeRequired, and its hostIP is cleared, until its metal-agent is upgraded too; upgrade the agents promptly. Nothing routes to hostIP yet, so serving is unaffected. The dial-back verifier image's curl must be 7.57 or later with a TLS library that accepts a self-signed certificate as its own trust anchor; the default curlimages/curl image does. ([7e7fbaa](https://github.com/defilantech/LLMKube/commit/7e7fbaab1e29eb96ebdc381597bd416313ded036))
* **upgrade:** Metal engines now inherit only PATH, HOME, USER, LOGNAME, TMPDIR, LANG, TZ, LC_*, HF_HOME and HF_HUB_CACHE from the agent's environment, plus the variables the agent sets for each runtime. If an engine relies on another variable from the agent's launchd environment (for example a GGML or MLX tuning variable, or proxy settings for llama-server's own `-hf` download), list it in `--engine-env-passthrough`. Engines adopted from a previous agent process keep their old environment until they restart; run `llmkube-metal-agent stop-engines` after the bootout to apply it at once. ([6d4fba0](https://github.com/defilantech/LLMKube/commit/6d4fba07e6ba1df175358342090c0c76aacc625d))
* **upgrade:** on the Proxy data plane, a ModelRouter rule with match.requiredCapabilities now sends requests only to the backends that advertise all of them, under every strategy. A primary-fallback rule no longer sends to, or falls back to, a backend that lacks them; when every capable backend fails, the request fails instead of landing on an incapable one. ([e533192](https://github.com/defilantech/LLMKube/commit/e533192534ab7b9b80e31c47deb73f6beafdafb3))
* **upgrade:** on the Proxy data plane, ModelRouter rules with strategy: shadow now send a copy of each request to the rule's other backends, including external ones, which bill those requests. A shadow rule with one backend now fails validation, and one that mirrors to a ModelPool member fails the compile and keeps the previous config. ([40266ab](https://github.com/defilantech/LLMKube/commit/40266abf856fe9d8c512772d12dd00e622d42109))
* **upgrade:** on the Proxy data plane, ModelRouter rules with strategy: weighted now split requests by backend weight instead of sending all of them to the first backend. weight: 0 drains a backend, matching the Gateway data plane. A weighted rule whose backends cannot take traffic now fails validation, and a weighted rule across two members of one ModelPool fails the compile and keeps the previous config. ([7b34a43](https://github.com/defilantech/LLMKube/commit/7b34a43456de866b1981df2e30bc9fa92b760b85))
* **upgrade:** the Metal agent now reads a Model's spec.sourceSecretRef only when the Secret is labeled inference.llmkube.dev/model-source-credentials=true; otherwise the InferenceService is refused with SourceSecretNotAllowed. Before upgrading the agent, label each credentials Secret your Metal Models use: `kubectl label secret <name> -n <namespace> inference.llmkube.dev/model-source-credentials=true`. For one release, `--allow-unlabeled-source-secrets` keeps the old behavior with a warning; it is deprecated. A Hugging Face source whose Secret cannot be read is now refused instead of downloading anonymously. ([eaecad3](https://github.com/defilantech/LLMKube/commit/eaecad36a16480c753497a9e0317640c106f8d0c))
* **upgrade:** the powermetrics sudoers rule now names the exact command line the agent runs, with the sampling interval rendered in. Upgrading the agent does not change an installed /etc/sudoers.d/llmkube-powermetrics: on hosts that installed it, re-run `make install-powermetrics-sudo` (with `APPLE_POWER_INTERVAL_MS=<ms>` if the agent uses a non-default `--apple-power-interval`), then check with `sudo -ln | grep powermetrics` that the rule ends in `-i` followed by a number. ([d28c55f](https://github.com/defilantech/LLMKube/commit/d28c55f1b141f161e416fc997ba260c5011109dc))

## [0.10.14](https://github.com/defilantech/LLMKube/compare/v0.10.13...v0.10.14) (2026-10-29)


### Features

* **cli:** send the endpoint API key from llmkube benchmark ([#2297](https://github.com/defilantech/LLMKube/issues/2297)) ([df2e008](https://github.com/defilantech/LLMKube/commit/df2e008fe61d8a4c0bc87557b51599d3a1bb5fc3))
* **router:** add spec.proxy.drainTimeout for the router-proxy shutdown ([#2304](https://github.com/defilantech/LLMKube/issues/2304)) ([113e009](https://github.com/defilantech/LLMKube/commit/113e009a2dcbec62ad911cb8f09daf444779ac69))
* **router:** opt-in client address and caller header on the audit log ([#2288](https://github.com/defilantech/LLMKube/issues/2288)) ([4d1faac](https://github.com/defilantech/LLMKube/commit/4d1faacb70fb3418a739e0daf78a1faae0be3514))


### Bug Fixes

* **controller:** keep a ModelPool resident the router re-activates during a reclaim ([#2290](https://github.com/defilantech/LLMKube/issues/2290)) ([857daf2](https://github.com/defilantech/LLMKube/commit/857daf2b13f056fa78db591a8c248cbddef86a52))
* **controller:** remove a key dropped from podLabels or podAnnotations from the pods ([#2289](https://github.com/defilantech/LLMKube/issues/2289)) ([ca5df08](https://github.com/defilantech/LLMKube/commit/ca5df0813eedea443d4976e349582ceb14cfaec7))
* **foreman:** route the remaining GitHub-only paths through the forge seams ([#2291](https://github.com/defilantech/LLMKube/issues/2291)) ([a333270](https://github.com/defilantech/LLMKube/commit/a333270afe5f91977e9f5af5b38cb1d9164fdaba))
* **metrics:** each binary serves only the metrics it records ([#2296](https://github.com/defilantech/LLMKube/issues/2296)) ([de8ca21](https://github.com/defilantech/LLMKube/commit/de8ca210029e53c5e71c237b94ce6fbc751b89c6))


### Documentation

* **modelpool:** leave member replicas out of GitOps manifests ([#2300](https://github.com/defilantech/LLMKube/issues/2300)) ([bcbc357](https://github.com/defilantech/LLMKube/commit/bcbc35744efafe213bf4802fe81dffe8cfc8d403))

## [0.10.13](https://github.com/defilantech/LLMKube/compare/v0.10.12...v0.10.13) (2026-10-28)


### Features

* **agent:** add the llmkube-metal-agent stop-engines command ([2cd2ec9](https://github.com/defilantech/LLMKube/commit/2cd2ec9d68998d801c7cf97bb17cb49e7833975f))
* **agent:** keep Metal engines serving across metal-agent restarts and adopt them on startup (refs [#2079](https://github.com/defilantech/LLMKube/issues/2079)) ([2cd2ec9](https://github.com/defilantech/LLMKube/commit/2cd2ec9d68998d801c7cf97bb17cb49e7833975f))
* **release:** sign and notarize the macOS release binaries ([#2233](https://github.com/defilantech/LLMKube/issues/2233)) ([f5ff962](https://github.com/defilantech/LLMKube/commit/f5ff96254a0ab702528ee59c84e292fb7afeae44))
* **router:** podLabels and podAnnotations for router-proxy pods ([#2285](https://github.com/defilantech/LLMKube/issues/2285)) ([a736e18](https://github.com/defilantech/LLMKube/commit/a736e1876f5da9041b4d58312cfcb98707f7d832))
* **router:** publish per-backend modalities and context length on /v1/models ([#2249](https://github.com/defilantech/LLMKube/issues/2249)) ([2887f54](https://github.com/defilantech/LLMKube/commit/2887f5463f59f9261bb22bb0a1ce9091d403ad46))


### Bug Fixes

* apply CRDs server-side in make install and make deploy ([#2275](https://github.com/defilantech/LLMKube/issues/2275)) ([edaa4f7](https://github.com/defilantech/LLMKube/commit/edaa4f75ab08dbd86e2feb576d627263d493d38a))
* **chart:** leave --init-container-user off when its value is unset ([#2286](https://github.com/defilantech/LLMKube/issues/2286)) ([ac541db](https://github.com/defilantech/LLMKube/commit/ac541dbaeceb8e7a4310f59fcec78c5cbc7e5ad7))
* **cli:** pin only single-writer claims and make the cache pod image configurable ([#2178](https://github.com/defilantech/LLMKube/issues/2178)) ([2fe250b](https://github.com/defilantech/LLMKube/commit/2fe250bb4ade020d814b04901b430a44fe6a5b77))
* **controller:** annotate router-proxy pods for scraping under --emit-scrape-annotations ([#2268](https://github.com/defilantech/LLMKube/issues/2268)) ([07fb7f4](https://github.com/defilantech/LLMKube/commit/07fb7f4ff1e2431afef76725be380b1d0471fbb1))
* **controller:** chown the cache root to the init container's uid when fsGroup is off ([#2273](https://github.com/defilantech/LLMKube/issues/2273)) ([c9d86ad](https://github.com/defilantech/LLMKube/commit/c9d86adc695a5a00f0ad6577bf55a81b7023dc01))
* **controller:** create no HPA for multiNode services ([#2272](https://github.com/defilantech/LLMKube/issues/2272)) ([c8d6f76](https://github.com/defilantech/LLMKube/commit/c8d6f769b5c90e424c8fa50cb8c454325c0428d9))
* **controller:** delete FUSE stager Jobs in the foreground without the feature-gated field ([#2269](https://github.com/defilantech/LLMKube/issues/2269)) ([e439f60](https://github.com/defilantech/LLMKube/commit/e439f6055f28207c3eca584e124c7aa97381ad8d))
* **controller:** make FUSE model-cache staging safe across stagers and serving pods ([#2276](https://github.com/defilantech/LLMKube/issues/2276)) ([6c7c1fe](https://github.com/defilantech/LLMKube/commit/6c7c1fe3e6de18678fae67f1e0cd86fa372d00bd))
* **controller:** point the router-proxy Service at the port the proxy listens on ([#2280](https://github.com/defilantech/LLMKube/issues/2280)) ([1c69118](https://github.com/defilantech/LLMKube/commit/1c69118734ba9d36c20bc4355f2e7d1c73490550))
* **controller:** run the stall-probe tests on a fake clock ([#2267](https://github.com/defilantech/LLMKube/issues/2267)) ([661856a](https://github.com/defilantech/LLMKube/commit/661856a2a13267c27d495235c82a6f7ede3a22ee))
* **router:** tell client cancellations, upstream errors and timeouts apart ([#2284](https://github.com/defilantech/LLMKube/issues/2284)) ([3a2ea74](https://github.com/defilantech/LLMKube/commit/3a2ea74309dc74143c87cad62c72955921c208a6))
* use vLLM's real TurboQuant KV cache types in the sample and docs ([#2270](https://github.com/defilantech/LLMKube/issues/2270)) ([3b4ffb6](https://github.com/defilantech/LLMKube/commit/3b4ffb6a66bb1f525da7cfa1418abd4526806410))


### Documentation

* **upgrade:** metal-agent engines now keep running when the agent stops and the next agent adopts them. To roll back to an older agent, run `launchctl bootout gui/$(id -u)/com.llmkube.metal-agent` and then `llmkube-metal-agent stop-engines` with the current binary before installing the older one, or every model is loaded twice. `make uninstall-metal-agent` stops the engines for you. Adopted engines keep the flags they started with; run stop-engines after the bootout to apply new defaults. ([2cd2ec9](https://github.com/defilantech/LLMKube/commit/2cd2ec9d68998d801c7cf97bb17cb49e7833975f))

## [0.10.12](https://github.com/defilantech/LLMKube/compare/v0.10.11...v0.10.12) (2026-10-27)


### Features

* **api:** add MetalNode, verified by a controller dial-back, with the agent reporting through its Lease ([#2235](https://github.com/defilantech/LLMKube/issues/2235)) ([fccc1bc](https://github.com/defilantech/LLMKube/commit/fccc1bc801cd8f48c8c095f17ec63919d185c819))
* **cli:** add llmkube metal join and leave, with agent token renewal ([#2246](https://github.com/defilantech/LLMKube/issues/2246)) ([b1f6602](https://github.com/defilantech/LLMKube/commit/b1f66028a6a204411209332ea162617b944fd585))
* **cli:** add llmkube metal token create and metal remove ([#2236](https://github.com/defilantech/LLMKube/issues/2236)) ([f54414a](https://github.com/defilantech/LLMKube/commit/f54414a5095af225edb057f766857586a9d98847))


### Bug Fixes

* **controller:** keep a ModelPool activation while its member is held at zero ([#2241](https://github.com/defilantech/LLMKube/issues/2241)) ([8fc4143](https://github.com/defilantech/LLMKube/commit/8fc4143afe54a8abbf9ab895d679b85600ea071c))
* **controller:** map sglangConfig.enablePrefixCaching onto --disable-radix-cache ([#2259](https://github.com/defilantech/LLMKube/issues/2259)) ([d499aa4](https://github.com/defilantech/LLMKube/commit/d499aa4f2a7acba6b9eedc6f734ba830484e7244))
* **controller:** stage under the cache lock when the init image's stat has no -f ([#2260](https://github.com/defilantech/LLMKube/issues/2260)) ([52241de](https://github.com/defilantech/LLMKube/commit/52241de5d805986bd825d746899cc45bcdff0bbf))
* **router:** list each backend on /v1/models under the id BackendNameMatch routes ([#2257](https://github.com/defilantech/LLMKube/issues/2257)) ([4627cfc](https://github.com/defilantech/LLMKube/commit/4627cfcaac47f943032664dfae26e95a1c9bc9c4))
* **router:** report moves off a quarantined pod as reason="quarantined" instead of reason="not_ready" ([faa7a5f](https://github.com/defilantech/LLMKube/commit/faa7a5fd83a72d2e5bae6741674fa421ced1fe50))
* **router:** rewrite vLLM and SGLang backends to the name they serve ([#2258](https://github.com/defilantech/LLMKube/issues/2258)) ([3d39111](https://github.com/defilantech/LLMKube/commit/3d39111a7d1435da782301c78bbeb22aa506bc18))
* validate multi-file cache staging on shared volumes ([#2185](https://github.com/defilantech/LLMKube/issues/2185)) ([e6eab85](https://github.com/defilantech/LLMKube/commit/e6eab857e190ad38d3ec625ab72657bca73152e0))

## [0.10.11](https://github.com/defilantech/LLMKube/compare/v0.10.10...v0.10.11) (2026-10-25)


### Features

* **api:** accept fp8, float16 and bfloat16 in vllmConfig.kvCacheDtype ([#2227](https://github.com/defilantech/LLMKube/issues/2227)) ([31eb943](https://github.com/defilantech/LLMKube/commit/31eb9434df6e6c4c60d0bfa6456a0e029a8c3c03))
* **api:** add spec.imagePullPolicy to InferenceService ([#2208](https://github.com/defilantech/LLMKube/issues/2208)) ([ec54d28](https://github.com/defilantech/LLMKube/commit/ec54d28a1257d84583a1f381fb90f40b967fd5ad))
* **controller:** move the SGLang defaults to v0.5.22 and report removed attention backends ([#2221](https://github.com/defilantech/LLMKube/issues/2221)) ([33f9bb1](https://github.com/defilantech/LLMKube/commit/33f9bb142f30c828bf52f91c2c5bcbe93cdbb5f4))
* **controller:** move the vLLM default to v0.32.0 and check every flag against it ([#2223](https://github.com/defilantech/LLMKube/issues/2223)) ([0144a4c](https://github.com/defilantech/LLMKube/commit/0144a4c74459377d5f9352b38325e2f0e8cea5d2))
* **controller:** run every llama.cpp default from one pinned build, b11854 ([#2220](https://github.com/defilantech/LLMKube/issues/2220)) ([052840e](https://github.com/defilantech/LLMKube/commit/052840e54716f47730e142ed4ed85aab2f2dd5a9))
* **router:** weigh LoadAware placement by estimated prefill tokens in flight ([#2193](https://github.com/defilantech/LLMKube/issues/2193)) ([a33735c](https://github.com/defilantech/LLMKube/commit/a33735c3331b37e19d02aadf16aafcbf59ec466b))


### Bug Fixes

* **controller:** render vllmConfig.speculative as --speculative-config ([#2210](https://github.com/defilantech/LLMKube/issues/2210)) ([191dcbd](https://github.com/defilantech/LLMKube/commit/191dcbd2bcc5b6678aa9766dc570589c08cb0019))
* **controller:** report sglangConfig tool-call parsers SGLang does not register ([#2228](https://github.com/defilantech/LLMKube/issues/2228)) ([90fed2e](https://github.com/defilantech/LLMKube/commit/90fed2e416d24bd0d716b15437bbd35ffb96cff9))

## [0.10.10](https://github.com/defilantech/LLMKube/compare/v0.10.9...v0.10.10) (2026-10-24)


### Features

* **controller:** add --model-cache-prep to skip the root cache prep ([#2206](https://github.com/defilantech/LLMKube/issues/2206)) ([8bcb973](https://github.com/defilantech/LLMKube/commit/8bcb97351c95e5cd9fb039eee4667c98cb3ffc30))
* **router:** compile dataPlane: AgentGateway to AgentgatewayModel ([#2162](https://github.com/defilantech/LLMKube/issues/2162)) ([26b1ef4](https://github.com/defilantech/LLMKube/commit/26b1ef4f8cc681b9e5e5de143b36a83a7c562822))


### Bug Fixes

* **controller:** report a prefetch as downloading while its downloader runs ([#2207](https://github.com/defilantech/LLMKube/issues/2207)) ([7699514](https://github.com/defilantech/LLMKube/commit/769951440c187459597e12933dcbb7253b246b56))
* **router:** let every waiter of a failed ModelPool swap see its outcome ([#2203](https://github.com/defilantech/LLMKube/issues/2203)) ([b95db62](https://github.com/defilantech/LLMKube/commit/b95db628e5b6176825a70869284b4c24ca7aaa20))

## [0.10.9](https://github.com/defilantech/LLMKube/compare/v0.10.8...v0.10.9) (2026-10-23)


### Features

* **api:** affinity and topology spread for the router proxy, rolling without surge under hard placement ([#2200](https://github.com/defilantech/LLMKube/issues/2200)) ([3a61700](https://github.com/defilantech/LLMKube/commit/3a6170073cdd3cf3ef5db4e132e06cb2a9a8ddba))
* **router:** proxy the Anthropic Messages API like chat completions ([#2201](https://github.com/defilantech/LLMKube/issues/2201)) ([86223aa](https://github.com/defilantech/LLMKube/commit/86223aa1efa7df0dbd181db24db6ec895978576a))


### Bug Fixes

* **router:** retry stale keep-alive connections and quarantine a pod only after two failures ([#2197](https://github.com/defilantech/LLMKube/issues/2197)) ([b279053](https://github.com/defilantech/LLMKube/commit/b2790538f19b01852b9c8134e8d13e5e31b467b9))

## [0.10.8](https://github.com/defilantech/LLMKube/compare/v0.10.7...v0.10.8) (2026-10-23)


### Features

* **api:** type the vLLM tool-call and reasoning parsers and admit GLM on SGLang ([#2168](https://github.com/defilantech/LLMKube/issues/2168)) ([fd64c72](https://github.com/defilantech/LLMKube/commit/fd64c72817ea3aac1f82fd283bab96183bd0b4a5))
* **controller:** add InferenceService spec.hubOffline for serving pods ([#2188](https://github.com/defilantech/LLMKube/issues/2188)) ([a911cb2](https://github.com/defilantech/LLMKube/commit/a911cb2947f5c43077bdec38d31de126c6ea6890))
* **controller:** keep 3 old ReplicaSets for LLMKube-managed Deployments by default ([#2182](https://github.com/defilantech/LLMKube/issues/2182)) ([5e1722f](https://github.com/defilantech/LLMKube/commit/5e1722f84177b83ac82ebc8c454c8f3c062291ec))
* **router:** honour endpoint nodePort and externalTrafficPolicy, add proxy runtimeClassName ([#2183](https://github.com/defilantech/LLMKube/issues/2183)) ([a8f9e57](https://github.com/defilantech/LLMKube/commit/a8f9e57da57c670afd2b0d1093195268284e7ce2))
* **router:** on pools under 3 pods, move a session only when its pod is KV-full ([#2192](https://github.com/defilantech/LLMKube/issues/2192)) ([f9b934c](https://github.com/defilantech/LLMKube/commit/f9b934c359dfbca29abee1b1eb2471a3b79b0f99))
* **router:** remember LoadAware sessions and move them only under real pressure ([#2180](https://github.com/defilantech/LLMKube/issues/2180)) ([1e8ce5a](https://github.com/defilantech/LLMKube/commit/1e8ce5a5088037f53ce2b5a5f5a626677b390ecb))


### Bug Fixes

* **router:** answer a ModelPool swap past swapBudget with 503 and Retry-After ([#2181](https://github.com/defilantech/LLMKube/issues/2181)) ([7c0d84e](https://github.com/defilantech/LLMKube/commit/7c0d84e94281677a17410877db127a82b2ae2b93))
* **router:** release request bodies once sent and raise the proxy's default memory limit ([#2196](https://github.com/defilantech/LLMKube/issues/2196)) ([140fd6b](https://github.com/defilantech/LLMKube/commit/140fd6bfa76613f08933e25e96c04414b06344fc))

## [0.10.7](https://github.com/defilantech/LLMKube/compare/v0.10.6...v0.10.7) (2026-10-23)


### Features

* **chart:** install the metal-agent RBAC from the Helm chart ([#2165](https://github.com/defilantech/LLMKube/issues/2165)) ([521e502](https://github.com/defilantech/LLMKube/commit/521e5028f36d27d56d0ec32712c3b2b60aedb7ba))
* **controller:** roll a multi-replica GPU service one pod at a time ([#2164](https://github.com/defilantech/LLMKube/issues/2164)) ([c4073cf](https://github.com/defilantech/LLMKube/commit/c4073cf26971e74088f29cc2b8930c62f89b39a9))
* **router:** load-aware, session-sticky placement for endpoint backends ([#2166](https://github.com/defilantech/LLMKube/issues/2166)) ([74cfb0e](https://github.com/defilantech/LLMKube/commit/74cfb0e39bbae0cd17a25af56539ca55495b56ad))
* **router:** the router proxy tracks endpoint backends' pods itself ([#2159](https://github.com/defilantech/LLMKube/issues/2159)) ([57070e1](https://github.com/defilantech/LLMKube/commit/57070e1e4b02b2f5d7e9fd7e16f528defbd28eae))

## [0.10.6](https://github.com/defilantech/LLMKube/compare/v0.10.5...v0.10.6) (2026-10-22)


### Features

* **controller:** prefetch per cache claim, gated by the InferenceService ([#2138](https://github.com/defilantech/LLMKube/issues/2138)) ([d76f398](https://github.com/defilantech/LLMKube/commit/d76f398f156b5435911c52a2126f7d67dc3de887))
* **router:** per-backend Endpoint Picker for dataPlane: AgentGateway ([#2157](https://github.com/defilantech/LLMKube/issues/2157)) ([c1bbe28](https://github.com/defilantech/LLMKube/commit/c1bbe2819418e249329fa551da9ae1b1ca0002eb))


### Bug Fixes

* **cli:** read the model cache from its own pod in cache list ([#2154](https://github.com/defilantech/LLMKube/issues/2154)) ([996abe9](https://github.com/defilantech/LLMKube/commit/996abe9e598de28557eb06fa5f83d48b9e5e858a))
* **controller:** refuse to repoint a same-name Service ([#2149](https://github.com/defilantech/LLMKube/issues/2149)) ([7965a1b](https://github.com/defilantech/LLMKube/commit/7965a1b8bef2e2367714c0c058183976761f79e1))
* **hf-listing:** read a tree size only when it is a whole number of bytes ([#2153](https://github.com/defilantech/LLMKube/issues/2153)) ([6e6723d](https://github.com/defilantech/LLMKube/commit/6e6723d132d8cb9ac57249a4b5ac19f4c9621e5e))
* **model:** report the staged total instead of status.size "0" ([#2150](https://github.com/defilantech/LLMKube/issues/2150)) ([f6710e7](https://github.com/defilantech/LLMKube/commit/f6710e72f1cb7a78de3293f5642d94f1fd4969e9))

## [0.10.5](https://github.com/defilantech/LLMKube/compare/v0.10.4...v0.10.5) (2026-10-21)


### Features

* add make gate and make test-affected, a cached parallel round gate ([#2106](https://github.com/defilantech/LLMKube/issues/2106)) ([e971675](https://github.com/defilantech/LLMKube/commit/e971675a53e240050da51e6e5c110689de6cdb98))
* **agent:** admit Metal models against memory already committed to running engines (closes [#2080](https://github.com/defilantech/LLMKube/issues/2080)) ([d2d2d43](https://github.com/defilantech/LLMKube/commit/d2d2d43653151cdb08bfbea4f1f6ccdd9e2aa9f7))
* **agent:** record each engine the metal-agent starts in the state directory (refs [#2079](https://github.com/defilantech/LLMKube/issues/2079)) ([0224d51](https://github.com/defilantech/LLMKube/commit/0224d5144a361bbdba91edab28310789931d747b))
* **controller:** add spec.startupTimeout for a bigger startup probe budget ([#2129](https://github.com/defilantech/LLMKube/issues/2129)) ([df0e9cd](https://github.com/defilantech/LLMKube/commit/df0e9cdae46ed3994561e0bf8cbbdc1ec0fff259))
* **controller:** set fsGroupChangePolicy OnRootMismatch with the default fsGroup (closes [#2058](https://github.com/defilantech/LLMKube/issues/2058)) ([2bd4538](https://github.com/defilantech/LLMKube/commit/2bd45386a046d705e73f1ff963e91987b22267c8))


### Bug Fixes

* **agent:** escalate to SIGKILL when stopping an engine the agent did not spawn ([0224d51](https://github.com/defilantech/LLMKube/commit/0224d5144a361bbdba91edab28310789931d747b))
* **agent:** keep the pressure block when an eviction teardown completed ([#2107](https://github.com/defilantech/LLMKube/issues/2107)) ([fd9ab77](https://github.com/defilantech/LLMKube/commit/fd9ab77618ff996cdf379a4e1b9a17d68efb470e))
* **agent:** replace a hung oMLX daemon instead of starting a second one ([#2105](https://github.com/defilantech/LLMKube/issues/2105)) ([a16c348](https://github.com/defilantech/LLMKube/commit/a16c348f11e4e5ada404440b18aae9eccd8b8105))
* **agent:** restart services evicted under memory pressure once memory recovers ([#2093](https://github.com/defilantech/LLMKube/issues/2093)) ([3db0ecc](https://github.com/defilantech/LLMKube/commit/3db0ecc2cc350960cacb7cacc9ed0b93b514be58))
* answer 400 for request bodies that are not valid JSON ([#2075](https://github.com/defilantech/LLMKube/issues/2075)) ([d9826ff](https://github.com/defilantech/LLMKube/commit/d9826ff497c0f2a5b0c80979ab002f2e0ba1b53f))
* **chart:** fail fast on shared cache without default storageclass and support existingClaim ([#2016](https://github.com/defilantech/LLMKube/issues/2016)) ([#2114](https://github.com/defilantech/LLMKube/issues/2114)) ([c4f7f3d](https://github.com/defilantech/LLMKube/commit/c4f7f3df7630f6d8fe92d5a40b57b3962065ee66))
* **chart:** gate llama.cpp InferenceAdmissionStalled on decode progress ([#2065](https://github.com/defilantech/LLMKube/issues/2065)) ([5b2f45d](https://github.com/defilantech/LLMKube/commit/5b2f45d8a5396c3aa7b3c804e4a846eb18a902ee))
* **cli:** make cache clear and delete --purge-cache remove entries ([#2134](https://github.com/defilantech/LLMKube/issues/2134)) ([2b668e2](https://github.com/defilantech/LLMKube/commit/2b668e22a916ec636e08a147d485480de497c4b2))
* **controller:** keep downloader credentials off curl's command line ([#2098](https://github.com/defilantech/LLMKube/issues/2098)) ([2207c2e](https://github.com/defilantech/LLMKube/commit/2207c2eb533472a77f0fd8a9b999ce1a1c3b1d25))
* **controller:** mount a memory-backed /dev/shm for multi-process vLLM, SGLang and TGI (closes [#2099](https://github.com/defilantech/LLMKube/issues/2099)) ([a68c98f](https://github.com/defilantech/LLMKube/commit/a68c98fbe72e4166038e12dbad1bb22c76e8b791))
* **controller:** refuse to overwrite or recreate a same-name Deployment ([#2096](https://github.com/defilantech/LLMKube/issues/2096)) ([b90c8aa](https://github.com/defilantech/LLMKube/commit/b90c8aa233d12fbf513cbcf17e7e14dad2fadc23))
* **model:** canonicalize HF repo IDs so a trailing slash stages ([#2128](https://github.com/defilantech/LLMKube/issues/2128)) ([9289ac6](https://github.com/defilantech/LLMKube/commit/9289ac6ea6419846b46e475adadcdf1608b2e42b))
* **modelpool:** stop swap thrash on reversals, idle-probe blindness, and abandoned loads ([#2130](https://github.com/defilantech/LLMKube/issues/2130)) ([#2135](https://github.com/defilantech/LLMKube/issues/2135)) ([e7dee43](https://github.com/defilantech/LLMKube/commit/e7dee43c64bd37c4e0b8dc505e369fe7c9c74de4))
* **model:** serialize downloaders that share a cache directory ([#2115](https://github.com/defilantech/LLMKube/issues/2115)) ([13eca01](https://github.com/defilantech/LLMKube/commit/13eca01a4490b88bcee565eba81200ee04cf7f4b))
* **sglang:** keep endpoint API keys out of process arguments ([#2122](https://github.com/defilantech/LLMKube/issues/2122)) ([7fdae50](https://github.com/defilantech/LLMKube/commit/7fdae503fb2ce6d067efcb2104b7482a4fee3bce))
* size metal-agent KV cache estimate from GQA attention shape ([#2102](https://github.com/defilantech/LLMKube/issues/2102)) ([a119234](https://github.com/defilantech/LLMKube/commit/a11923401db85d564393b1be47a1f9116f19bb78))


### Documentation

* cover per-request balancing in the ModelRouter page ([#2095](https://github.com/defilantech/LLMKube/issues/2095)) ([9ec4766](https://github.com/defilantech/LLMKube/commit/9ec476696c8c5b30baa275b62a161b8508f66f23))
* **model-cache:** correct the CephFS fsGroupPolicy claim and the PSA advice ([2bd4538](https://github.com/defilantech/LLMKube/commit/2bd45386a046d705e73f1ff963e91987b22267c8))
* state differentiation, audience, and project status up front ([#2100](https://github.com/defilantech/LLMKube/issues/2100)) ([ee27e20](https://github.com/defilantech/LLMKube/commit/ee27e20806a1885b10fcf31422f6f711bba4d630))
* **upgrade:** every InferenceService that uses the default pod security context rolls once on upgrade, because the generated pod template gains `fsGroupChangePolicy: OnRootMismatch` (a full model reload for large models) ([2bd4538](https://github.com/defilantech/LLMKube/commit/2bd45386a046d705e73f1ff963e91987b22267c8))
* **upgrade:** single-node vLLM, SGLang and TGI services with more than one GPU (or a tensor, pipeline or data-parallel size above 1) that do not mount /dev/shm themselves roll once on upgrade, because the generated pod template gains a memory-backed /dev/shm volume ([a68c98f](https://github.com/defilantech/LLMKube/commit/a68c98fbe72e4166038e12dbad1bb22c76e8b791))
* **upgrade:** the metal-agent now admits a model only if it fits in the Mac's budget minus the memory committed to models already running, so a Mac whose models add up to more than its budget refuses the extra ones; a Model memoryBudget or memoryFraction above the Mac's budget is clamped to it unless the agent runs with --allow-model-memory-budget-override ([d2d2d43](https://github.com/defilantech/LLMKube/commit/d2d2d43653151cdb08bfbea4f1f6ccdd9e2aa9f7))
* **upgrade:** the metal-agent now writes a record per engine under --state-dir/engines (both relay and legacy mode) and fails an engine start when it cannot write it; make sure the state directory (default ~/Library/Application Support/llmkube/metal-agent) is writable by the agent's user ([0224d51](https://github.com/defilantech/LLMKube/commit/0224d5144a361bbdba91edab28310789931d747b))

## [0.10.4](https://github.com/defilantech/LLMKube/compare/v0.10.3...v0.10.4) (2026-10-16)


### Features

* **agent:** cap the bytes a single Model download may write ([#2088](https://github.com/defilantech/LLMKube/issues/2088)) ([3852411](https://github.com/defilantech/LLMKube/commit/38524115a6ee882a26041e0d936e37c998b86680))
* **api:** endpoint API key and externalTrafficPolicy for InferenceService ([#2043](https://github.com/defilantech/LLMKube/issues/2043)) ([27a9214](https://github.com/defilantech/LLMKube/commit/27a9214d4dc4e0bd2f2c5374b306af85535ff89f))
* **controller:** detect a stalled watch path with a lease canary, bounded reconciles and stall alerts ([#2072](https://github.com/defilantech/LLMKube/issues/2072)) ([d00e0cf](https://github.com/defilantech/LLMKube/commit/d00e0cfab0009d2a2df9617f12d92c433610a0fd))
* **controller:** detect keyed pool siblings and vLLM env-var keys in ModelRouter ([#2068](https://github.com/defilantech/LLMKube/issues/2068)) ([78889f0](https://github.com/defilantech/LLMKube/commit/78889f0460c84441e45937016803fbd5a81b99fb))
* **controller:** detect ModelRouter backends keyed through --api-key on the command line ([#2063](https://github.com/defilantech/LLMKube/issues/2063)) ([3674acc](https://github.com/defilantech/LLMKube/commit/3674accef62124c37728a48edf6dabe9f3a0822b))
* **controller:** stage HF mirror repos with spec.files and expand globs from the repo listing ([#2071](https://github.com/defilantech/LLMKube/issues/2071)) ([9e5d7d3](https://github.com/defilantech/LLMKube/commit/9e5d7d3fb777f30a1ff7a764f5329b32e8b73263))


### Bug Fixes

* **agent:** health restarts stop the unhealthy engine first, wait for repeated failures, and back off ([#2090](https://github.com/defilantech/LLMKube/issues/2090)) ([407e02e](https://github.com/defilantech/LLMKube/commit/407e02e73d32d47582422a3d069179254bd56e84))
* **agent:** keep a Metal service running when its Model lookup fails transiently ([#2089](https://github.com/defilantech/LLMKube/issues/2089)) ([e22eeab](https://github.com/defilantech/LLMKube/commit/e22eeabf50da7725950a5198208bf896287c8e4b))
* **controller:** merge DRA pod scheduling fields and reject multiNode with resourceClaims ([#2062](https://github.com/defilantech/LLMKube/issues/2062)) ([9319745](https://github.com/defilantech/LLMKube/commit/9319745bd79fde8695aa4a631e1bfe998050b977))
* no device-plugin GPU limit when a Model uses DRA resourceClaims ([#2060](https://github.com/defilantech/LLMKube/issues/2060)) ([8c3e434](https://github.com/defilantech/LLMKube/commit/8c3e434d583dd50b3c1027bb7c71eb2d83951067))


### Documentation

* APISIX in front of LLMKube ([#2053](https://github.com/defilantech/LLMKube/issues/2053)) ([16286c6](https://github.com/defilantech/LLMKube/commit/16286c681f4cc7b8555a80793468ee11f0d3b36d))
* **metal:** fix install commands and update the quickstart for relay mode ([#2087](https://github.com/defilantech/LLMKube/issues/2087)) ([8bc7c6f](https://github.com/defilantech/LLMKube/commit/8bc7c6f6da47bd3fee15a125d3e2c4bb096baf59))
* use an extension-less link in the GPU fault guide ([#2056](https://github.com/defilantech/LLMKube/issues/2056)) ([780e710](https://github.com/defilantech/LLMKube/commit/780e7102ff8c8a9794d0a42f3c1b7b5c5c93c27a))

## [0.10.3](https://github.com/defilantech/LLMKube/compare/v0.10.2...v0.10.3) (2026-10-13)


### Features

* **api:** accept SGLang's Blackwell attention backends; flag flash_attn ([#2033](https://github.com/defilantech/LLMKube/issues/2033)) ([2385fd4](https://github.com/defilantech/LLMKube/commit/2385fd4befed24206a23ec07eb13eaf80b983a26))
* **chart:** alert on GPU faults the device plugin ignores ([#2031](https://github.com/defilantech/LLMKube/issues/2031)) ([e4697ef](https://github.com/defilantech/LLMKube/commit/e4697ef43bbd6fcb0dfae470a21ae593f427a7d7))
* **controller:** add opt-in vLLM engine-stall liveness probe ([#2022](https://github.com/defilantech/LLMKube/issues/2022)) ([429434a](https://github.com/defilantech/LLMKube/commit/429434ae578f496275c17acb99e57d4435398974))
* **controller:** apply the Model's HF_ENDPOINT mirror to runtime downloads ([#2039](https://github.com/defilantech/LLMKube/issues/2039)) ([cbececa](https://github.com/defilantech/LLMKube/commit/cbececa980d197311fc0350fbc843f732c6ca797))
* **controller:** stall-aware liveness for SGLang pods; share the detector ([#2029](https://github.com/defilantech/LLMKube/issues/2029)) ([212b014](https://github.com/defilantech/LLMKube/commit/212b0142daf44f25796ad174099862b7836b94dc))
* **router:** serve POST /v1/completions on the router-proxy ([#2019](https://github.com/defilantech/LLMKube/issues/2019)) ([1724a02](https://github.com/defilantech/LLMKube/commit/1724a0228db2e5dbdb67a9d45078f43cfc2d24d3))


### Bug Fixes

* **controller:** bind SGLang dual-stack so it can become Ready on IPv4 clusters ([#2028](https://github.com/defilantech/LLMKube/issues/2028)) ([7d87c7e](https://github.com/defilantech/LLMKube/commit/7d87c7eb57086529fb6092226a1af04575c02867))
* **controller:** bound multiNode recreates and keep the failure evidence ([#1996](https://github.com/defilantech/LLMKube/issues/1996)) ([3331610](https://github.com/defilantech/LLMKube/commit/3331610a6fa31f281ea7c4482e533b6040de008a))
* **controller:** refuse to overwrite or delete a same-name HPA ([#2010](https://github.com/defilantech/LLMKube/issues/2010)) ([09affe5](https://github.com/defilantech/LLMKube/commit/09affe5cfabf760967d00a199b5ac3ac66055c95))
* **controller:** report a missing CA ConfigMap instead of wedging pods ([#1995](https://github.com/defilantech/LLMKube/issues/1995)) ([c624e02](https://github.com/defilantech/LLMKube/commit/c624e023e003a4623524e35738e7df41fec3b05c))
* **controller:** report AutoscalingReady=True when the HPA is managed ([#2012](https://github.com/defilantech/LLMKube/issues/2012)) ([b877ee5](https://github.com/defilantech/LLMKube/commit/b877ee5ac8b175bce39ef1dc73fac89d9f19448a))
* **controller:** split reconcileMultiNodeGroup under the gocyclo limit ([#2000](https://github.com/defilantech/LLMKube/issues/2000)) ([023a5c4](https://github.com/defilantech/LLMKube/commit/023a5c4a673fa5412d5fe83c2b1aef4daac64b77))
* **controller:** stop the prefetch status loop while the CA ConfigMap is missing ([#2037](https://github.com/defilantech/LLMKube/issues/2037)) ([b0b3cc6](https://github.com/defilantech/LLMKube/commit/b0b3cc6bc105f57b18ad9e9b0a906e3f8e07a5c9))
* **foreman-agent:** make the repo package's git env hermetic and forward GIT_CONFIG_* ([#2014](https://github.com/defilantech/LLMKube/issues/2014)) ([62837d9](https://github.com/defilantech/LLMKube/commit/62837d988b8e3a8753c02f533a965541dc47e1d6))
* **router:** compile AgentGateway mode against Gateway API Inference Extension v1 ([#1990](https://github.com/defilantech/LLMKube/issues/1990)) ([ce817ba](https://github.com/defilantech/LLMKube/commit/ce817ba73974eaae2c3fed7c08d3d47c1f516727))
* **router:** refuse to adopt same-name router-proxy objects ([#2008](https://github.com/defilantech/LLMKube/issues/2008)) ([e8f190a](https://github.com/defilantech/LLMKube/commit/e8f190adc01bc94a1902b97cfea4979e09577eaf))
* **router:** remove router-proxy objects for routers not in Proxy mode ([#2006](https://github.com/defilantech/LLMKube/issues/2006)) ([c04f824](https://github.com/defilantech/LLMKube/commit/c04f82428011c33d703aae2e1942be4ffd0446f9))
* **router:** stop truncating streams at the header timeout; quarantine stalled streams ([#2026](https://github.com/defilantech/LLMKube/issues/2026)) ([c4335c9](https://github.com/defilantech/LLMKube/commit/c4335c950057557214e1ecdb3e7fb983b2254755))
* **router:** time only upstream silence in the stream idle guard ([#2035](https://github.com/defilantech/LLMKube/issues/2035)) ([933426c](https://github.com/defilantech/LLMKube/commit/933426cf94aaa62d47126a933500d4bbfee49e40))


### Documentation

* **air-gapped:** cover vLLM and SGLang safetensors checkpoints ([#1993](https://github.com/defilantech/LLMKube/issues/1993)) ([4d3fa70](https://github.com/defilantech/LLMKube/commit/4d3fa7022ce935f8a52d6f42cda5095ff06c8f84))
* replace deprecated Strix Halo GTT sizing with TTM parameters ([#2003](https://github.com/defilantech/LLMKube/issues/2003)) ([09d8d73](https://github.com/defilantech/LLMKube/commit/09d8d73bd39cdaa92baa3b5817536037c68e4675))

## [0.10.2](https://github.com/defilantech/LLMKube/compare/v0.10.1...v0.10.2) (2026-10-07)


### Features

* **agent:** size s3:// sources for Metal memory admission ([#1976](https://github.com/defilantech/LLMKube/issues/1976)) ([1913d9a](https://github.com/defilantech/LLMKube/commit/1913d9a6d3af56f5d7aa0e301bd5c185950c14a9))
* **chart:** add extraObjects for extra manifests ([#1977](https://github.com/defilantech/LLMKube/issues/1977)) ([54b8da6](https://github.com/defilantech/LLMKube/commit/54b8da6dd32ccb018b0104f42a5c3810ce9d4e06))
* **controller:** verify model digests for multi-file and pvc:// sources ([#1984](https://github.com/defilantech/LLMKube/issues/1984)) ([d1a40ac](https://github.com/defilantech/LLMKube/commit/d1a40ac6d2c2b588cc719073838b2523f43f94a5))
* **inferenceservice:** opt-in Model staging for the generic runtime ([#1962](https://github.com/defilantech/LLMKube/issues/1962)) ([78a35a7](https://github.com/defilantech/LLMKube/commit/78a35a716b925aafeb5d29b5b5b8addd90d6fae1))
* **inferenceservice:** per-service storageClassName for the model cache ([#1969](https://github.com/defilantech/LLMKube/issues/1969)) ([4c5d26a](https://github.com/defilantech/LLMKube/commit/4c5d26aac011796016ffe0a067854a2b885538d4))
* **model:** require a Socair attestation before a Model is served ([#1968](https://github.com/defilantech/LLMKube/issues/1968)) ([a9926d9](https://github.com/defilantech/LLMKube/commit/a9926d99954bb4b32856db8f13a1b3ca062592ff))
* **model:** steer prefetch placement with prefetchNodeSelector ([#1970](https://github.com/defilantech/LLMKube/issues/1970)) ([6d92f27](https://github.com/defilantech/LLMKube/commit/6d92f2779bd2b486d70066fbf0d4b232042d4c95))


### Bug Fixes

* **agent:** serve oMLX models under the served model name ([#1989](https://github.com/defilantech/LLMKube/issues/1989)) ([bd9d28f](https://github.com/defilantech/LLMKube/commit/bd9d28fc00d640386a76a4384055072ba7b9d88b))
* **agent:** share the model digest stamp format with the init container ([#1985](https://github.com/defilantech/LLMKube/issues/1985)) ([2e8a8d1](https://github.com/defilantech/LLMKube/commit/2e8a8d13ea511b86a0a5d0a748a8eb4f4648848b))
* **controller:** clear stale WaitingForMetalAgent on Ready metal services ([#1975](https://github.com/defilantech/LLMKube/issues/1975)) ([967e687](https://github.com/defilantech/LLMKube/commit/967e687d5f46d001dafa295854da94eaa4080070))
* **controller:** verify spec.sha256 in the model download init container ([#1971](https://github.com/defilantech/LLMKube/issues/1971)) ([73ce071](https://github.com/defilantech/LLMKube/commit/73ce071d419c23e64d20c0068a69458c8cd2267c))
* **router:** rewrite oMLX backends to the served model id ([#1987](https://github.com/defilantech/LLMKube/issues/1987)) ([e791b4e](https://github.com/defilantech/LLMKube/commit/e791b4e2b5a809e276bd2ab70e52534eefebf93c))
* **security:** guard the Metal relay token Secret and stop signing cross-host S3 redirects ([#1958](https://github.com/defilantech/LLMKube/issues/1958)) ([96e150e](https://github.com/defilantech/LLMKube/commit/96e150e6e879cd584fd334943cf6abb1c6652d76))


### Documentation

* add the init-image verify-helper design spike ([#1981](https://github.com/defilantech/LLMKube/issues/1981)) ([#1986](https://github.com/defilantech/LLMKube/issues/1986)) ([a5835cf](https://github.com/defilantech/LLMKube/commit/a5835cf37d74a1ec53029bde204962d6b8eddef2))
* **labs:** Qwen3.8-Flash-Next on Gufo on one Strix Halo ([#1966](https://github.com/defilantech/LLMKube/issues/1966)) ([0a66ad6](https://github.com/defilantech/LLMKube/commit/0a66ad63a0bbb14af3cfc869ceef15f6cf2f1935))

## [0.10.1](https://github.com/defilantech/LLMKube/compare/v0.10.0...v0.10.1) (2026-09-30)


### Features

* **model:** resume interrupted multi-file downloads ([#1948](https://github.com/defilantech/LLMKube/issues/1948)) ([4275797](https://github.com/defilantech/LLMKube/commit/4275797faacfaf6f3fbea353bd76c98fb2bbf138))


### Bug Fixes

* **metal-agent:** harden the Metal agent for 0.10.1 ([#1954](https://github.com/defilantech/LLMKube/issues/1954)) ([99a4dec](https://github.com/defilantech/LLMKube/commit/99a4dec9fe02490fe5ed2484ef68b96c881e6c51))


### Documentation

* **security:** list supported versions 0.10.x and 0.9.x, and the Metal agent and Foreman in scope ([#1946](https://github.com/defilantech/LLMKube/issues/1946)) ([d511e04](https://github.com/defilantech/LLMKube/commit/d511e04fc3fe454c71185653c312c3b8c96dd235))

## [0.10.0](https://github.com/defilantech/LLMKube/compare/v0.9.30...v0.10.0) (2026-09-29)


### ⚠ BREAKING CHANGES

* **metal-agent:** serve engines on loopback behind an authenticated ingress ([#1945](https://github.com/defilantech/LLMKube/issues/1945))

### Features

* **controller:** front Metal InferenceServices with an authenticated relay ([#1944](https://github.com/defilantech/LLMKube/issues/1944)) ([37be11b](https://github.com/defilantech/LLMKube/commit/37be11bbbbab6caecd1abdfadc042d90bb5fdeb4))
* **metal-agent:** serve engines on loopback behind an authenticated ingress ([#1945](https://github.com/defilantech/LLMKube/issues/1945)) ([cf55427](https://github.com/defilantech/LLMKube/commit/cf55427aec8478c680516d493a6c96b1225afce5))
* **metal-agent:** tensorfold runtime for MLX speculative decoding ([#1923](https://github.com/defilantech/LLMKube/issues/1923)) ([8c9820c](https://github.com/defilantech/LLMKube/commit/8c9820c45de1681cb0fa6868a91db1032668539d))


### Bug Fixes

* **api:** let InferenceService select Metal runtimes and fall back to the agent flag ([#1912](https://github.com/defilantech/LLMKube/issues/1912)) ([19191b4](https://github.com/defilantech/LLMKube/commit/19191b4dfc06f9878f88f4b44092b04331bcc826))
* **metal-agent:** enforce a typed allowlist on extraArgs ([#1941](https://github.com/defilantech/LLMKube/issues/1941)) ([c09a4be](https://github.com/defilantech/LLMKube/commit/c09a4bebdc0ce894606479d667d797696c606950))
* **metal-agent:** enforce allowed roots on local model paths ([#1939](https://github.com/defilantech/LLMKube/issues/1939)) ([bcdd27f](https://github.com/defilantech/LLMKube/commit/bcdd27f875b5d70948dc69482ef8c824142b9516))
* **metal-agent:** fail fast when llama-server exits during startup ([#1917](https://github.com/defilantech/LLMKube/issues/1917)) ([23f1fc6](https://github.com/defilantech/LLMKube/commit/23f1fc689570e883099d735b3d47d5d03d3e8ea9))
* **metal-agent:** fail fast when mlx-server exits during startup ([#1929](https://github.com/defilantech/LLMKube/issues/1929)) ([c55f535](https://github.com/defilantech/LLMKube/commit/c55f5359e59e1e566fe008c3cfdaec7e1dc576ee))
* **metal-agent:** fail fast when vllm-swift exits during startup ([#1928](https://github.com/defilantech/LLMKube/issues/1928)) ([46e4e96](https://github.com/defilantech/LLMKube/commit/46e4e96f35c4b64e4bde877e417b325b3981d87f))
* **metal-agent:** load local-path GGUF sources in place instead of downloading ([#1920](https://github.com/defilantech/LLMKube/issues/1920)) ([6c045b4](https://github.com/defilantech/LLMKube/commit/6c045b4c2be99fa01b11e52bb40bc81208249824))
* **metal-agent:** never overwrite or delete a Service or EndpointSlice it does not own ([#1932](https://github.com/defilantech/LLMKube/issues/1932)) ([799194a](https://github.com/defilantech/LLMKube/commit/799194ae454b4c097b2ba719e3b4565afa5dc043))
* **metal-agent:** size file:// model sources in the memory estimate ([#1930](https://github.com/defilantech/LLMKube/issues/1930)) ([39b1ef6](https://github.com/defilantech/LLMKube/commit/39b1ef669124c70efefbb00835146e3259619759))
* **metal-agent:** spell mlock as --load-mode on llama.cpp 0.5.0+ ([#1916](https://github.com/defilantech/LLMKube/issues/1916)) ([f760639](https://github.com/defilantech/LLMKube/commit/f760639b92295b1688008a4f21595d9495ffac17))
* **metal:** stop routing to a Metal endpoint nothing is serving ([#1921](https://github.com/defilantech/LLMKube/issues/1921)) ([75c792f](https://github.com/defilantech/LLMKube/commit/75c792fc05224bf0e80e88e153ec5f65486582e8))

## [0.9.30](https://github.com/defilantech/LLMKube/compare/v0.9.29...v0.9.30) (2026-09-25)


### Features

* **downloader:** authenticate to a Hugging Face mirror named by HF_ENDPOINT ([#1902](https://github.com/defilantech/LLMKube/issues/1902)) ([efce19b](https://github.com/defilantech/LLMKube/commit/efce19be47ac7b69e0542b6277ce3baa3784cbd7))
* **downloader:** log newline-terminated download progress ([#1897](https://github.com/defilantech/LLMKube/issues/1897)) ([e4cf5fd](https://github.com/defilantech/LLMKube/commit/e4cf5fd8caef5db8d1258880f8b6a9dfc9c6fd74))
* **foreman:** verify-equipped scan-gate loop reproducing image scans before the verdict ([#1847](https://github.com/defilantech/LLMKube/issues/1847)) ([4a0938c](https://github.com/defilantech/LLMKube/commit/4a0938c8d44478a3dfc84b9166be3ab8ddf86115))
* **llamacpp:** report a clean model ID via --alias ([#1898](https://github.com/defilantech/LLMKube/issues/1898)) ([ed97bb4](https://github.com/defilantech/LLMKube/commit/ed97bb47d0ec65dddbe8fb70102109ade93cd979))
* **model:** serve oci:// model sources via Kubernetes ImageVolume ([#1379](https://github.com/defilantech/LLMKube/issues/1379)) ([#1855](https://github.com/defilantech/LLMKube/issues/1855)) ([03ac98c](https://github.com/defilantech/LLMKube/commit/03ac98c91f37d9392242a74ade981ee4378e1505))
* **router:** charge budgeted streams by requesting upstream usage ([#1888](https://github.com/defilantech/LLMKube/issues/1888)) ([6259d7c](https://github.com/defilantech/LLMKube/commit/6259d7cc187f0859242ea0359c5c4b8d6be4f609))
* **router:** enforce token and dollar budgets in the proxy data plane ([#434](https://github.com/defilantech/LLMKube/issues/434)) ([#1853](https://github.com/defilantech/LLMKube/issues/1853)) ([1ec7e23](https://github.com/defilantech/LLMKube/commit/1ec7e23b89e38df91889efc71aceed42074302c5))
* **router:** surface budget utilization on ModelRouter status ([#1889](https://github.com/defilantech/LLMKube/issues/1889)) ([3051e42](https://github.com/defilantech/LLMKube/commit/3051e42a065d138a98985d682f030fa27d7bd969))
* **samples:** three-Spark DeepSeek-V4.1-Flash ring at 512K with vision, keep-warm, memory guard ([#1858](https://github.com/defilantech/LLMKube/issues/1858)) ([791518d](https://github.com/defilantech/LLMKube/commit/791518d4803e10dd9363d4e370f429df78596b13))


### Bug Fixes

* **build:** evaluate GINKGO_SEED once so the logged seed is the one used ([#1817](https://github.com/defilantech/LLMKube/issues/1817)) ([#1841](https://github.com/defilantech/LLMKube/issues/1841)) ([a6a00c1](https://github.com/defilantech/LLMKube/commit/a6a00c1638a54b1daaf899db167699c2c5b0eb93))
* **controller:** make the InferenceService a first-class scale target ([#1881](https://github.com/defilantech/LLMKube/issues/1881)) ([#1882](https://github.com/defilantech/LLMKube/issues/1882)) ([d5afc1c](https://github.com/defilantech/LLMKube/commit/d5afc1c49252b060cdef0fe9183ef5bc5272baaa))
* **e2e:** bound the E2E request pods and give the suite an explicit test timeout ([#1876](https://github.com/defilantech/LLMKube/issues/1876)) ([3788972](https://github.com/defilantech/LLMKube/commit/37889721d08b6f83232a38b4ea01bfd8133c2986))
* **federation:** enforce and honor the edge's heartbeat push cadence ([#1874](https://github.com/defilantech/LLMKube/issues/1874)) ([08b5bf3](https://github.com/defilantech/LLMKube/commit/08b5bf3a5c2af79b311265e2628cb641c3223cd7))
* **foreman:** confirm a missing planned child against the uncached reader ([#1744](https://github.com/defilantech/LLMKube/issues/1744)) ([#1893](https://github.com/defilantech/LLMKube/issues/1893)) ([d316268](https://github.com/defilantech/LLMKube/commit/d3162687d656ac30bfe3082bcf7e3e3e0c2ca2d6))
* **foreman:** keep the coder's PR description across a fix cycle ([#1777](https://github.com/defilantech/LLMKube/issues/1777)) ([#1892](https://github.com/defilantech/LLMKube/issues/1892)) ([1e35a91](https://github.com/defilantech/LLMKube/commit/1e35a915692ccc84e5cfbbb3b5b7ded9f9f133f7))
* **helm:** cap composed Service names at 63 chars ([#1885](https://github.com/defilantech/LLMKube/issues/1885)) ([#1886](https://github.com/defilantech/LLMKube/issues/1886)) ([81e5e41](https://github.com/defilantech/LLMKube/commit/81e5e41f38b0f363f21e16eb1cbf242d9184f210))
* **release:** pre-0.9.30 blockers in federation, netpol, router buffer ([#1899](https://github.com/defilantech/LLMKube/issues/1899)) ([109ab83](https://github.com/defilantech/LLMKube/commit/109ab83392264c5e0623a34ced66164afa1a279b))


### Documentation

* **agents:** refresh AGENTS.md and add a reference check ([#1891](https://github.com/defilantech/LLMKube/issues/1891)) ([ea8687f](https://github.com/defilantech/LLMKube/commit/ea8687f38df900d465f26162e7e42ad0070a5dcd))
* evaluate OCI ImageVolume as a model source ([#1379](https://github.com/defilantech/LLMKube/issues/1379)) ([#1854](https://github.com/defilantech/LLMKube/issues/1854)) ([8bc24ff](https://github.com/defilantech/LLMKube/commit/8bc24ff798e37d026f3d1389a40d0afeb29f9072))
* **labs:** add the DeepSeek-V4.1-Flash EXL3 one-Spark and three-Spark ring lab builds ([#1848](https://github.com/defilantech/LLMKube/issues/1848)) ([77b5813](https://github.com/defilantech/LLMKube/commit/77b581337dbc504e43e65a008e9cee1b1c75430e))
* record the image-vs-artifact constraint in the OCI evaluation ([#1379](https://github.com/defilantech/LLMKube/issues/1379)) ([#1859](https://github.com/defilantech/LLMKube/issues/1859)) ([210564d](https://github.com/defilantech/LLMKube/commit/210564d0a7888f0a87253d11143f25d01f0b2c08))

## [0.9.29](https://github.com/defilantech/LLMKube/compare/v0.9.28...v0.9.29) (2026-09-16)


### Bug Fixes

* **controller:** keep generated args when a non-CLI runtime overrides command ([#1843](https://github.com/defilantech/LLMKube/issues/1843)) ([c262265](https://github.com/defilantech/LLMKube/commit/c262265a88a82549565d42788e33f8d38fe55c0c))

## [0.9.28](https://github.com/defilantech/LLMKube/compare/v0.9.27...v0.9.28) (2026-09-16)


### Features

* **runtime:** honor spec.args verbatim when spec.command is overridden ([#1829](https://github.com/defilantech/LLMKube/issues/1829)) ([f2fcc09](https://github.com/defilantech/LLMKube/commit/f2fcc09a33aa52d26cd75e43d8537dfc388523c0))


### Bug Fixes

* **foreman:** let the coder resolve a rebase conflict instead of failing loud ([#1840](https://github.com/defilantech/LLMKube/issues/1840)) ([8dfd531](https://github.com/defilantech/LLMKube/commit/8dfd531f2f4a9ed9971cad15e0333f596ee3c34a))
* **router:** bound pool swaps and stop stale deactivate racing a new activation ([#1838](https://github.com/defilantech/LLMKube/issues/1838)) ([a598ec7](https://github.com/defilantech/LLMKube/commit/a598ec7740641fe4c74fefa5fad6051a795179c1))
* **router:** rewrite model to served name on IfIdle fall-through ([#1836](https://github.com/defilantech/LLMKube/issues/1836)) ([8276b50](https://github.com/defilantech/LLMKube/commit/8276b509aa6d6f9ee9c78d7a3b0db54e82558f48))


### Documentation

* **labs:** Qwen3.8-Flash-Next with MTP on one Strix Halo ([#1832](https://github.com/defilantech/LLMKube/issues/1832)) ([3acb00d](https://github.com/defilantech/LLMKube/commit/3acb00ddc05a30945b92acbfe67d6cccd469e02c))

## [0.9.27](https://github.com/defilantech/LLMKube/compare/v0.9.26...v0.9.27) (2026-09-14)


### Bug Fixes

* **deps:** bump google.golang.org/grpc to the CVE-2026-84445 fix ([#1823](https://github.com/defilantech/LLMKube/issues/1823)) ([cff58b5](https://github.com/defilantech/LLMKube/commit/cff58b532de2dabfbd9362abd1c98dc844b02c85))

## [0.9.26](https://github.com/defilantech/LLMKube/compare/v0.9.25...v0.9.26) (2026-09-14)


### Features

* **controller:** metric-gated idle probe for the generic runtime ([#1802](https://github.com/defilantech/LLMKube/issues/1802)) ([750be58](https://github.com/defilantech/LLMKube/commit/750be58dfa5542ec34a74c82e2fa10d9441ea8a9))
* **controller:** ModelPool reclaim policy returns the slot to spec.default after idle ([#1796](https://github.com/defilantech/LLMKube/issues/1796)) ([9fd13cd](https://github.com/defilantech/LLMKube/commit/9fd13cd8e16ead745b1fee1a303ca5f442ac029b))
* **foreman:** expose node label on FleetNode metrics for fleet joins ([#1785](https://github.com/defilantech/LLMKube/issues/1785)) ([5db0f7c](https://github.com/defilantech/LLMKube/commit/5db0f7c2e0a4309aaa15372c6c71e8c61a99e3dd))
* **foreman:** serve Agents from Anthropic-native endpoints ([#1811](https://github.com/defilantech/LLMKube/issues/1811)) ([a2e2b2e](https://github.com/defilantech/LLMKube/commit/a2e2b2ea9b6976c34cbaf219de3d3aa2fd94cf54))
* **inferenceservice:** add resources.memoryLimit to decouple ceiling from reservation ([#1764](https://github.com/defilantech/LLMKube/issues/1764)) ([53e5090](https://github.com/defilantech/LLMKube/commit/53e5090f6a097c380f6106e469ea740041ec66e7))
* **model:** resume interrupted single-file downloads via a content-keyed partial ([#1765](https://github.com/defilantech/LLMKube/issues/1765)) ([#1807](https://github.com/defilantech/LLMKube/issues/1807)) ([e3384f4](https://github.com/defilantech/LLMKube/commit/e3384f46f1e7ede48d275133c6eacecc92554ddd))
* **router:** mount /v1/embeddings and /v1/rerank on the proxy ([#1819](https://github.com/defilantech/LLMKube/issues/1819)) ([3af89e9](https://github.com/defilantech/LLMKube/commit/3af89e9cb8e56bd20cea39197d9fa325f59f47b0))
* **router:** opt-in endpoint-level backends for per-request balancing ([#1820](https://github.com/defilantech/LLMKube/issues/1820)) ([d9349e2](https://github.com/defilantech/LLMKube/commit/d9349e28b7aa9cb94d86625065f30d979404c9b6))
* **router:** poolActivation IfIdle serves the warm member when the incumbent is busy ([#1787](https://github.com/defilantech/LLMKube/issues/1787)) ([d211a53](https://github.com/defilantech/LLMKube/commit/d211a53c4a00c0a44f832397b91095870ea546d8))
* **samples:** three-Spark ring DeepSeek-V4.1-Flash EXL3 TP3 samples and the multi-node guide section ([#1816](https://github.com/defilantech/LLMKube/issues/1816)) ([6cb8389](https://github.com/defilantech/LLMKube/commit/6cb8389861b26f9649fd9f3ae7deaae9f92b8eac))


### Bug Fixes

* **agent:** resolve hf:// model sources on the metal path ([#1759](https://github.com/defilantech/LLMKube/issues/1759)) ([#1789](https://github.com/defilantech/LLMKube/issues/1789)) ([0d4879c](https://github.com/defilantech/LLMKube/commit/0d4879c503bf936cd1b2ac3778d86af758de5e4b))
* **controller:** hold a multiNode group while a member is staging ([#1757](https://github.com/defilantech/LLMKube/issues/1757)) ([#1806](https://github.com/defilantech/LLMKube/issues/1806)) ([116ba95](https://github.com/defilantech/LLMKube/commit/116ba95cb293b6681f1532a7b7f615b95fbd1dc3))
* **controller:** probe multiNode worker rendezvous, fix readyMembers ([#1781](https://github.com/defilantech/LLMKube/issues/1781)) ([#1782](https://github.com/defilantech/LLMKube/issues/1782)) ([97acb8e](https://github.com/defilantech/LLMKube/commit/97acb8eac270af9eac442eac36be2f8e840781a7))
* **controller:** re-resolve a Model when spec.source changes ([#1767](https://github.com/defilantech/LLMKube/issues/1767)) ([#1805](https://github.com/defilantech/LLMKube/issues/1805)) ([9149419](https://github.com/defilantech/LLMKube/commit/9149419575e2ac2231fd2dfe09500198bf265434))
* **foreman-chart:** name the FleetNode in the stale-heartbeat alert ([#1779](https://github.com/defilantech/LLMKube/issues/1779)) ([#1783](https://github.com/defilantech/LLMKube/issues/1783)) ([d4138d2](https://github.com/defilantech/LLMKube/commit/d4138d2c64fe49fa7b29206939b37c0cd72b98f8))
* **foreman:** anchor coder rail diffs to the resolved upstream base SHA ([#1803](https://github.com/defilantech/LLMKube/issues/1803)) ([08ce692](https://github.com/defilantech/LLMKube/commit/08ce6927cc6214ff379255ffde436260dcf0d719))
* **foreman:** clear a FleetNode reservation whose AgenticTask was deleted ([#1791](https://github.com/defilantech/LLMKube/issues/1791)) ([#1804](https://github.com/defilantech/LLMKube/issues/1804)) ([0cc53c4](https://github.com/defilantech/LLMKube/commit/0cc53c4ae414060d3f11aff3d3738d90b42e99b0))
* **foreman:** drain tasks before agent exit ([#1799](https://github.com/defilantech/LLMKube/issues/1799)) ([9b22e73](https://github.com/defilantech/LLMKube/commit/9b22e7364c4476c62fb8ec210dad44056a27ecff))
* **foreman:** omit issue references from the reviewer prompt when the payload carries none ([#1761](https://github.com/defilantech/LLMKube/issues/1761)) ([#1808](https://github.com/defilantech/LLMKube/issues/1808)) ([36e0e0b](https://github.com/defilantech/LLMKube/commit/36e0e0bb2a49793bab62f42b3d2415c66fcf637b))
* **foreman:** reap orphaned in-cluster FleetNodes when agent pods disappear ([#1778](https://github.com/defilantech/LLMKube/issues/1778)) ([#1792](https://github.com/defilantech/LLMKube/issues/1792)) ([9fbee34](https://github.com/defilantech/LLMKube/commit/9fbee34cdaf28237c831175f9eac2479ce8f24d5))
* **foreman:** reject unverified reviewer GO ([#1801](https://github.com/defilantech/LLMKube/issues/1801)) ([27910ed](https://github.com/defilantech/LLMKube/commit/27910ed9e09ea7b014f2180af03a4d3e8cfccc3c))
* **foreman:** tell a spin from a real max-turns burn ([#1814](https://github.com/defilantech/LLMKube/issues/1814)) ([3e93fe4](https://github.com/defilantech/LLMKube/commit/3e93fe4e3ec0666240a67ca4e647027d0e982794))
* **foreman:** use the coder's PR description when the PR opens on review GO ([#1768](https://github.com/defilantech/LLMKube/issues/1768)) ([#1776](https://github.com/defilantech/LLMKube/issues/1776)) ([bff8344](https://github.com/defilantech/LLMKube/commit/bff8344c766ec35f5e019cb46f652b82e5ff365c))
* **grafana:** separate decode throughput axis ([#1815](https://github.com/defilantech/LLMKube/issues/1815)) ([bf77989](https://github.com/defilantech/LLMKube/commit/bf77989c94542b7e4ba0e75f211dd489f3c04d9b))
* **model:** re-resolve a Model whose spec changed when no cache key exists ([#1818](https://github.com/defilantech/LLMKube/issues/1818)) ([81be593](https://github.com/defilantech/LLMKube/commit/81be593387ef3697926b06a3f5c3398d34edab38))
* **rollout:** do not defer a scale-from-zero rollout as PodsBusy ([#1794](https://github.com/defilantech/LLMKube/issues/1794)) ([062332f](https://github.com/defilantech/LLMKube/commit/062332f67712459936551e16cc0a4221c64411c1))
* **router:** return 503 + Retry-After when every IfIdle backend skips busy ([#1797](https://github.com/defilantech/LLMKube/issues/1797)) ([396177d](https://github.com/defilantech/LLMKube/commit/396177d7ac8791d7dd9c5c1980af110a61e4bc75))


### Documentation

* **labs:** reference build for GLM-5.3-Flash EXL3 on two DGX Sparks ([#1784](https://github.com/defilantech/LLMKube/issues/1784)) ([cbdbb25](https://github.com/defilantech/LLMKube/commit/cbdbb2539ee08d5f84cd415385aa22ed877d8a1c))

## [0.9.25](https://github.com/defilantech/LLMKube/compare/v0.9.24...v0.9.25) (2026-09-05)


### Features

* **foreman:** diff-coverage gate for added lines no test executes ([#1728](https://github.com/defilantech/LLMKube/issues/1728)) ([9666346](https://github.com/defilantech/LLMKube/commit/96663461f18c9a15cc56ed004fcf53eac4bde2a7))
* **foreman:** enforce reviewer execution runs via a no-test-run rail ([#1747](https://github.com/defilantech/LLMKube/issues/1747)) ([152811a](https://github.com/defilantech/LLMKube/commit/152811a5b050494bb6e107464d030d8f41b35f0f))
* **foreman:** live turn stream so a coder run can be watched as it happens ([#1717](https://github.com/defilantech/LLMKube/issues/1717)) ([34b9564](https://github.com/defilantech/LLMKube/commit/34b9564d93e27ca09c48d85ec0a9d7df0efa44ac))
* **foreman:** report missing planned children in Dispatched condition ([#1743](https://github.com/defilantech/LLMKube/issues/1743)) ([e9ce0ff](https://github.com/defilantech/LLMKube/commit/e9ce0ffd7ad9e9802582e0d4fc1f3a3b14d82fc2))
* **modelrouter:** AgentGateway data plane beside Proxy and Gateway ([#1711](https://github.com/defilantech/LLMKube/issues/1711)) ([af497b6](https://github.com/defilantech/LLMKube/commit/af497b675196b8e795bc9c4e7d810aa27f20fc5c))
* **model:** send a Hugging Face token on operator-driven downloads ([#1750](https://github.com/defilantech/LLMKube/issues/1750)) ([#1758](https://github.com/defilantech/LLMKube/issues/1758)) ([5ef4fa0](https://github.com/defilantech/LLMKube/commit/5ef4fa03f8c65998d1ed5b3841fd86c849b8b02e))
* multi-node inference groups (spec.multiNode) for vLLM ([#1746](https://github.com/defilantech/LLMKube/issues/1746)) ([b56c080](https://github.com/defilantech/LLMKube/commit/b56c08058084ba00876eb001096abdadd80e34a2))
* **observability:** pin the llama.cpp metric contract ([#1186](https://github.com/defilantech/LLMKube/issues/1186)) ([#1754](https://github.com/defilantech/LLMKube/issues/1754)) ([da6dda9](https://github.com/defilantech/LLMKube/commit/da6dda9dabbc96edd7401bc221be57b08af25185))


### Bug Fixes

* **agent:** sign s3:// model fetches on the metal path ([#1709](https://github.com/defilantech/LLMKube/issues/1709)) ([3f30570](https://github.com/defilantech/LLMKube/commit/3f305703d6a5027e57efd9fedf19ab7c7ac9dc35))
* **agent:** skip comment-only hunks in the per-hunk mutation pass ([#1742](https://github.com/defilantech/LLMKube/issues/1742)) ([82c0ffd](https://github.com/defilantech/LLMKube/commit/82c0ffd60bdcdc570b862dc748197ea177adebde))
* **controller:** bound inference container memory with a limit, and validate the quantity at admission ([#1726](https://github.com/defilantech/LLMKube/issues/1726)) ([e4a3669](https://github.com/defilantech/LLMKube/commit/e4a3669afe3fcc4be46c9d4de8368a62216432bc))
* **controller:** make zero-findings scope-overlap demotion inert ([#1737](https://github.com/defilantech/LLMKube/issues/1737)) ([8a44529](https://github.com/defilantech/LLMKube/commit/8a445297be8ac7f43bf306750a7fd3b0ca5ec080))
* **foreman:** bound the dependency wait when TimeoutSeconds is unset ([#1736](https://github.com/defilantech/LLMKube/issues/1736)) ([db98633](https://github.com/defilantech/LLMKube/commit/db986338a9c468e908f2e6f6a2a670d34804bc7d))
* **foreman:** clear Dispatched condition on terminal Workloads ([#1741](https://github.com/defilantech/LLMKube/issues/1741)) ([9786684](https://github.com/defilantech/LLMKube/commit/9786684f612dc645cf9e797ab64fbdfc1e327f03))
* **foreman:** pass upstreamURL to the coder post-push envtest gate ([#1732](https://github.com/defilantech/LLMKube/issues/1732)) ([8d47306](https://github.com/defilantech/LLMKube/commit/8d47306b5ea98021c11c5a5b2ca2885f38fd70ae))
* **foreman:** preserve the workspace when the agent loop ends unsuccessfully ([#1716](https://github.com/defilantech/LLMKube/issues/1716)) ([d17a7dd](https://github.com/defilantech/LLMKube/commit/d17a7dd8bbd9a1f52f0974c702cc544bb6d1e46f))
* **foreman:** report gate Job DeadlineExceeded as GATE-ERROR and make the gate deadline settable ([#1748](https://github.com/defilantech/LLMKube/issues/1748)) ([#1751](https://github.com/defilantech/LLMKube/issues/1751)) ([ef69b4c](https://github.com/defilantech/LLMKube/commit/ef69b4c09f08f648d21590d6367cce75c746e3aa))
* **foreman:** report rejected submissions on max-turns INCOMPLETE ([#1714](https://github.com/defilantech/LLMKube/issues/1714)) ([e4f88e9](https://github.com/defilantech/LLMKube/commit/e4f88e9885ffe9152b3d6647c9c62aed5571e155))
* **foreman:** report the packages the diff-coverage gate could not measure ([#1734](https://github.com/defilantech/LLMKube/issues/1734)) ([15ba740](https://github.com/defilantech/LLMKube/commit/15ba7408b3f3b4f4c9e138c42acba565209565b9))
* **foreman:** validate resolvedBy before ALREADY-RESOLVED skips verification ([#1730](https://github.com/defilantech/LLMKube/issues/1730)) ([2b35d71](https://github.com/defilantech/LLMKube/commit/2b35d71454058abe91cdf5a22c5a42e6890ebceb))


### Documentation

* **labs:** link the build page absolutely so the site prerender resolves it ([#1756](https://github.com/defilantech/LLMKube/issues/1756)) ([5543aa9](https://github.com/defilantech/LLMKube/commit/5543aa986fd6e0522d6d3c64cd15d426972a3d3b))
* **labs:** reference build for DeepSeek V4 Flash Vision on two DGX Sparks ([#1755](https://github.com/defilantech/LLMKube/issues/1755)) ([e80fd7d](https://github.com/defilantech/LLMKube/commit/e80fd7da01b5b69a9ce5bec41c99781f44376b9c))

## [0.9.24](https://github.com/defilantech/LLMKube/compare/v0.9.23...v0.9.24) (2026-08-29)


### Features

* **foreman:** make draft PR creation configurable per Agent ([#1707](https://github.com/defilantech/LLMKube/issues/1707)) ([b8c040c](https://github.com/defilantech/LLMKube/commit/b8c040c55f971663f7850bf38b30b05efa5b3131))

## [0.9.23](https://github.com/defilantech/LLMKube/compare/v0.9.22...v0.9.23) (2026-08-28)


### Features

* **foreman:** per-hunk mutation coverage for envtest packages ([#1705](https://github.com/defilantech/LLMKube/issues/1705)) ([45a5bce](https://github.com/defilantech/LLMKube/commit/45a5bce2e489ab60bda618b0a594a07b84d19892))
* **foreman:** publish Job-mode supervision capacity to FleetNode status ([#1700](https://github.com/defilantech/LLMKube/issues/1700)) ([c8078bb](https://github.com/defilantech/LLMKube/commit/c8078bb8bccbc0931b299ff0d2675b34a7d8c81b))
* **githubpr:** open Foreman PRs as drafts and keep the reviewer's body ([#1703](https://github.com/defilantech/LLMKube/issues/1703)) ([4cb10b9](https://github.com/defilantech/LLMKube/commit/4cb10b9e66c7c5074eae6a2d53141bc293e29e9d))


### Bug Fixes

* **foreman:** bound and surface a missing-dependency wait ([#1698](https://github.com/defilantech/LLMKube/issues/1698)) ([badfe7b](https://github.com/defilantech/LLMKube/commit/badfe7bed4582df365c6707254b0fb2d66bf1407))
* **foreman:** refresh the PR body after a fix cycle ([#1704](https://github.com/defilantech/LLMKube/issues/1704)) ([a6bf02a](https://github.com/defilantech/LLMKube/commit/a6bf02add610f872f1fd01cd2006419751cd9e9a))


### Documentation

* **spark:** correct the containerd config path that bricks a node ([#1702](https://github.com/defilantech/LLMKube/issues/1702)) ([3be2bbb](https://github.com/defilantech/LLMKube/commit/3be2bbb7799b1d3f982ae373df8ee94b52f45d2f))

## [0.9.22](https://github.com/defilantech/LLMKube/compare/v0.9.21...v0.9.22) (2026-08-28)


### Features

* **chart:** alert when an engine is up but not serving ([#1624](https://github.com/defilantech/LLMKube/issues/1624)) ([35142e5](https://github.com/defilantech/LLMKube/commit/35142e5367a57a47a5fdd577c3484699dd1411d4))


### Bug Fixes

* **docker:** upgrade base packages so the foreman-agent image passes Trivy ([#1696](https://github.com/defilantech/LLMKube/issues/1696)) ([7a0dba5](https://github.com/defilantech/LLMKube/commit/7a0dba562689a03be6f335b5057c03387ca19b6f))

## [0.9.21](https://github.com/defilantech/LLMKube/compare/v0.9.20...v0.9.21) (2026-08-28)


### Features

* **chart:** expose foreman-agent rollout strategy and grace period per pool ([#1647](https://github.com/defilantech/LLMKube/issues/1647)) ([f26150c](https://github.com/defilantech/LLMKube/commit/f26150cd8a4baf8102f86df04775c92e44196fac))
* **cli:** llmkube foreman run, the unattended orchestration loop ([#1653](https://github.com/defilantech/LLMKube/issues/1653)) ([c4b0a64](https://github.com/defilantech/LLMKube/commit/c4b0a648ab7b6c5bee6804f35c7bc75267198c01))
* **foreman:** add a rollup bucket for cross-stage contradictions ([#1690](https://github.com/defilantech/LLMKube/issues/1690)) ([cf9f794](https://github.com/defilantech/LLMKube/commit/cf9f7942ae051aa2e66620495c448e32f6cd540a))
* **foreman:** block dependents of a contradicting dependency ([#1695](https://github.com/defilantech/LLMKube/issues/1695)) ([9be57c2](https://github.com/defilantech/LLMKube/commit/9be57c2ff55a6f16e30d43f840c7c41c36925d7f))
* **foreman:** record claim and facts alongside cross-stage contradictions ([#1682](https://github.com/defilantech/LLMKube/issues/1682)) ([0a35fc4](https://github.com/defilantech/LLMKube/commit/0a35fc4996e8b36f1e21c3709dc339e369319fbb))
* **foreman:** require per-clause coverage of an issue's stated behaviour ([#1671](https://github.com/defilantech/LLMKube/issues/1671)) ([7c6368e](https://github.com/defilantech/LLMKube/commit/7c6368e3037f2e220db670412d686833e4e503d8))
* **foreman:** wire the coder stage into cross-stage contradictions (Rule 1) ([#1680](https://github.com/defilantech/LLMKube/issues/1680)) ([c166662](https://github.com/defilantech/LLMKube/commit/c166662def70f3137e66214da83d51760d4a7682))
* **foreman:** wire the cross-stage contradiction detector into the reviewer path ([#1675](https://github.com/defilantech/LLMKube/issues/1675)) ([a73f6fa](https://github.com/defilantech/LLMKube/commit/a73f6fabd918a582ca0d3c7c5a18f82032ef3c0c))
* **foreman:** wire the gate stage into cross-stage contradictions (Rule 4) ([#1681](https://github.com/defilantech/LLMKube/issues/1681)) ([178ad61](https://github.com/defilantech/LLMKube/commit/178ad616dfe6a3627481db19d4205252b9a5877e))
* **helm:** support cert-manager for the webhook serving cert ([#1646](https://github.com/defilantech/LLMKube/issues/1646)) ([fe77c9c](https://github.com/defilantech/LLMKube/commit/fe77c9c47fc71898c54a459039bff9c038460060))


### Bug Fixes

* **controller:** populate status.acceleration by matching the current llama.cpp log format and reading the log head ([#1677](https://github.com/defilantech/LLMKube/issues/1677)) ([3825420](https://github.com/defilantech/LLMKube/commit/38254203c80fd8dc630af6c10b936261e5d72bf8))
* **foreman-agent:** keep claiming in pollOnce until a slot is full ([#1665](https://github.com/defilantech/LLMKube/issues/1665)) ([691f464](https://github.com/defilantech/LLMKube/commit/691f46472afdae102bed00d824aad12d1395ec26))
* **foreman:** do not open a fix iteration for an empty demoted NO-GO ([#1641](https://github.com/defilantech/LLMKube/issues/1641)) ([4ac7e6b](https://github.com/defilantech/LLMKube/commit/4ac7e6bee39349d493496c7f599228cf104df9c6))
* **foreman:** fill the transcript budget when truncating ([#1673](https://github.com/defilantech/LLMKube/issues/1673)) ([76ce407](https://github.com/defilantech/LLMKube/commit/76ce40756e5cf275c884be531a2fd66e16cb366b))
* **foreman:** make the ALREADY-RESOLVED cascade-skip transitive ([#1689](https://github.com/defilantech/LLMKube/issues/1689)) ([6f9a10c](https://github.com/defilantech/LLMKube/commit/6f9a10c2f930269330864af4e8e770f896f48efe))
* **foreman:** make verdictClaimed first-writer-wins so demotion provenance survives a second rail ([#1683](https://github.com/defilantech/LLMKube/issues/1683)) ([0e01114](https://github.com/defilantech/LLMKube/commit/0e011142b8e7eed0403110738eb570dc47fa5294))
* **foreman:** round-robin Job-mode placement across eligible nodes ([#1669](https://github.com/defilantech/LLMKube/issues/1669)) ([e7a6b73](https://github.com/defilantech/LLMKube/commit/e7a6b7375ed173e28113d2116949467648f89d83))
* **foreman:** wire the deleted-reference rail into the coder GO path ([#1666](https://github.com/defilantech/LLMKube/issues/1666)) ([fe8057a](https://github.com/defilantech/LLMKube/commit/fe8057adb0cd168af2b304bedfe0b9e0673c7b57))
* **foreman:** wire the pre-flight staleness check into coder dispatch ([#1670](https://github.com/defilantech/LLMKube/issues/1670)) ([436a918](https://github.com/defilantech/LLMKube/commit/436a918b1d98aa077b7fedf704c9c183b6602718))
* **foreman:** wire the reviewer diff gate so an ungrounded GO is recorded ([#1668](https://github.com/defilantech/LLMKube/issues/1668)) ([a9b048c](https://github.com/defilantech/LLMKube/commit/a9b048c7daf7b7ed15dd353cb18cce458f9e5606))
* **prefetch:** honour InferenceService modelCache.claimName ([#1691](https://github.com/defilantech/LLMKube/issues/1691)) ([0201e29](https://github.com/defilantech/LLMKube/commit/0201e292f5828b07e45ef80dca3057effc7de583))
* **test:** make the archival failure-injection tests uid-independent ([#1658](https://github.com/defilantech/LLMKube/issues/1658)) ([2acaa15](https://github.com/defilantech/LLMKube/commit/2acaa153454f2d92c24d606c71a5980b6e55f59f))

## [0.9.20](https://github.com/defilantech/LLMKube/compare/v0.9.19...v0.9.20) (2026-08-24)


### Features

* **foreman:** opt-in archival of task audit records and transcripts ([#1655](https://github.com/defilantech/LLMKube/issues/1655)) ([c577133](https://github.com/defilantech/LLMKube/commit/c577133c7f1b5d49ddf4d1f7c936dfd5c72595f0))
* **foreman:** report the Kubernetes node on FleetNode.status, not as identity ([#1649](https://github.com/defilantech/LLMKube/issues/1649)) ([7563e8a](https://github.com/defilantech/LLMKube/commit/7563e8a8165c5997a854a21ee31345459b66ceeb))


### Bug Fixes

* **controller:** carry Model tolerations onto the prefetch Job ([#1622](https://github.com/defilantech/LLMKube/issues/1622)) ([d0db838](https://github.com/defilantech/LLMKube/commit/d0db838a6ca442a1adf70b64cc023eb18eb86e48))
* **controller:** clear the controller's own schedulingStatus once a service is Ready ([#1633](https://github.com/defilantech/LLMKube/issues/1633)) ([315f34d](https://github.com/defilantech/LLMKube/commit/315f34db6387da888bbcc4d65eabf75b35e44376))
* Empty payload.repo silently defeats the upstream-base fetch: task branches cut from a stale fork HEAD ([#1625](https://github.com/defilantech/LLMKube/issues/1625)) ([#1626](https://github.com/defilantech/LLMKube/issues/1626)) ([27a015a](https://github.com/defilantech/LLMKube/commit/27a015a279863392bbac33dc06e46fa4a1087d39))
* **foreman:** carry the in-pod result extras on every Job-mode branch ([#1657](https://github.com/defilantech/LLMKube/issues/1657)) ([d1ce51c](https://github.com/defilantech/LLMKube/commit/d1ce51c589ab0b3f45d273df29b98483ea1db675))
* **foreman:** free the agent's in-process slot while a Job-mode task runs ([#1635](https://github.com/defilantech/LLMKube/issues/1635)) ([0d64fbb](https://github.com/defilantech/LLMKube/commit/0d64fbb5b823ec9c530cdb010a871d4c76707188))
* **foreman:** gate the make-invoked CI checks, and pin them against the workflows ([#1642](https://github.com/defilantech/LLMKube/issues/1642)) ([4e7ab7b](https://github.com/defilantech/LLMKube/commit/4e7ab7b74313c6bf9064d8a0d939a8338b0c8f3f))
* **foreman:** make the CustomResourceState config produce usable metrics ([#1650](https://github.com/defilantech/LLMKube/issues/1650)) ([1620443](https://github.com/defilantech/LLMKube/commit/1620443af3560926801718b33ddf3592dac1e690))


### Documentation

* add ROCm host-retune runbook for &gt;64GB on Strix Halo ([#1387](https://github.com/defilantech/LLMKube/issues/1387)) ([fff5e59](https://github.com/defilantech/LLMKube/commit/fff5e59cf1735aeaa0b4d932505fdaa23a07bfd5))
* fix guide instructions that fail against the shipped API ([#1629](https://github.com/defilantech/LLMKube/issues/1629)) ([fba0bf4](https://github.com/defilantech/LLMKube/commit/fba0bf4d8cdeab13d521f0fa32da8272a2c4a0d1))
* **proposals:** foreman run, an unattended orchestration loop ([#1652](https://github.com/defilantech/LLMKube/issues/1652)) ([df57f49](https://github.com/defilantech/LLMKube/commit/df57f490c1f4aa01ccb5dbf6e8dbf238aaee3a18))
* reframe the multi-GPU guide from an Issue [#2](https://github.com/defilantech/LLMKube/issues/2) validation plan into a deployment guide ([#1631](https://github.com/defilantech/LLMKube/issues/1631)) ([907ac8d](https://github.com/defilantech/LLMKube/commit/907ac8d8ee5bef229562ec5340ecdcb9e0576f0d))
* **runbook:** correct the metal-agent memory-pressure runbook against pkg/agent ([#1630](https://github.com/defilantech/LLMKube/issues/1630)) ([f665674](https://github.com/defilantech/LLMKube/commit/f6656741234aa605d3f891598663df142a815171))
* serving one model across two DGX Sparks via llama.cpp RPC ([#1620](https://github.com/defilantech/LLMKube/issues/1620)) ([7eaf04b](https://github.com/defilantech/LLMKube/commit/7eaf04b46b2aa5ea4f7939f2751df412128be86b))

## [0.9.19](https://github.com/defilantech/LLMKube/compare/v0.9.18...v0.9.19) (2026-08-20)


### Features

* **foreman:** content-based test-coverage vouch for feature-named test files ([#1614](https://github.com/defilantech/LLMKube/issues/1614)) ([477a599](https://github.com/defilantech/LLMKube/commit/477a599b06f3196438a055ab419a7661846587ba))
* **foreman:** deterministic cross-stage contradiction detection ([#1589](https://github.com/defilantech/LLMKube/issues/1589)) ([0bd102a](https://github.com/defilantech/LLMKube/commit/0bd102a95514d33066b016f5edae278d3986257b))
* **foreman:** execution-verification section in the reviewer rubric ([#1617](https://github.com/defilantech/LLMKube/issues/1617)) ([03702a0](https://github.com/defilantech/LLMKube/commit/03702a0a54858ad21fcd398adceee4786f9b8564))
* **foreman:** extract behaviour clauses from an issue body ([#1590](https://github.com/defilantech/LLMKube/issues/1590)) ([041fab7](https://github.com/defilantech/LLMKube/commit/041fab76c7901589c86f96c586b275c7291d8b7a))
* **foreman:** implement the Agent Validated condition and stamp under-configured runs ([#1611](https://github.com/defilantech/LLMKube/issues/1611)) ([61e65a4](https://github.com/defilantech/LLMKube/commit/61e65a4d3435256a3605614fc2ab6cfbe9d9bd3b))
* **foreman:** let GateProfile declare a test-layout convention ([#1607](https://github.com/defilantech/LLMKube/issues/1607)) ([16b42ce](https://github.com/defilantech/LLMKube/commit/16b42ce0ffd8f88cb907e0fde79118a8c754ad64))
* **foreman:** MCP call aggregation for the foreman.audit.v1 record ([#1591](https://github.com/defilantech/LLMKube/issues/1591)) ([7b8e489](https://github.com/defilantech/LLMKube/commit/7b8e489763490824967a7b9327de020204606b7c))
* **foreman:** rail detecting a GO from a reviewer that never diffed ([#1588](https://github.com/defilantech/LLMKube/issues/1588)) ([376fa58](https://github.com/defilantech/LLMKube/commit/376fa5869015d1dbc90998064a6574c63ad6f94a))
* **foreman:** test-layout mapping for parallel test trees ([#1592](https://github.com/defilantech/LLMKube/issues/1592)) ([df7f719](https://github.com/defilantech/LLMKube/commit/df7f719b468919da69a68f1f3e7bf3d005d6b708))
* **foreman:** vouch modified test files on their added lines ([#1619](https://github.com/defilantech/LLMKube/issues/1619)) ([dd6087b](https://github.com/defilantech/LLMKube/commit/dd6087bb117495b3d3dd6f0d485c10e99ad9d3e0))


### Bug Fixes

* **chart:** grant the inference operator batch/jobs and pods/log, and stop the RBAC guard covering one operator with the other's grants ([#1595](https://github.com/defilantech/LLMKube/issues/1595)) ([bb8d505](https://github.com/defilantech/LLMKube/commit/bb8d5050c663b0538a137bceb06b1238814866e4))
* **controller:** bound the prefetch Job read and stop one Model stalling the rest ([#1598](https://github.com/defilantech/LLMKube/issues/1598)) ([82f4e47](https://github.com/defilantech/LLMKube/commit/82f4e47081da1fa85c14879dd6f5037f27dc62f5))
* **foreman:** decide bash writes on the command word, not a substring ([#1587](https://github.com/defilantech/LLMKube/issues/1587)) ([9a0aaba](https://github.com/defilantech/LLMKube/commit/9a0aaba99e56148e13905db24c3aa9699a226de7))
* **foreman:** record why a reviewer rail could not run ([#1606](https://github.com/defilantech/LLMKube/issues/1606)) ([135ba88](https://github.com/defilantech/LLMKube/commit/135ba88f5bbf36745c68561e67979110a2b052f2))
* **foreman:** skip the NoSystemPrompt floor for deterministic agents ([#1615](https://github.com/defilantech/LLMKube/issues/1615)) ([3c99ac0](https://github.com/defilantech/LLMKube/commit/3c99ac04d0bf3770ac7028a996f2db9e7e24adff))


### Documentation

* **foreman:** document gateProfile.testLayout ([#1612](https://github.com/defilantech/LLMKube/issues/1612)) ([4466e6f](https://github.com/defilantech/LLMKube/commit/4466e6fd87d60c991703e603ecac5d4d3125196e))

## [0.9.18](https://github.com/defilantech/LLMKube/compare/v0.9.17...v0.9.18) (2026-08-18)


### Features

* **controller:** architecture-aware runtime placement ([#1544](https://github.com/defilantech/LLMKube/issues/1544)) ([6694d0b](https://github.com/defilantech/LLMKube/commit/6694d0b010e64834e884a81f85412f7082ec9adf))
* **controller:** speculativeDecoding.draftModel for companion-file drafters ([#1564](https://github.com/defilantech/LLMKube/issues/1564)) ([a8526a8](https://github.com/defilantech/LLMKube/commit/a8526a848ba018e38bbdbcbca86286a1b79c5b85))
* **controller:** surface actual GPU offload in InferenceService status ([#1566](https://github.com/defilantech/LLMKube/issues/1566)) ([a2335c6](https://github.com/defilantech/LLMKube/commit/a2335c60929f62b97d5d63943a04c13b68a319ea))
* draft-model speculative decoding on InferenceService ([#1533](https://github.com/defilantech/LLMKube/issues/1533)) ([81881d6](https://github.com/defilantech/LLMKube/commit/81881d6813563bd3210089d6dabb3e642869468b))
* **foreman:** add optional Agent.spec.maxConcurrentTasks to bound in-flight tasks ([#1546](https://github.com/defilantech/LLMKube/issues/1546)) ([0afa9c9](https://github.com/defilantech/LLMKube/commit/0afa9c9d6e7e402330ce3fc39aacfe363142ea3d))
* **foreman:** flag issue references removed by a diff ([#1574](https://github.com/defilantech/LLMKube/issues/1574)) ([0f2d30d](https://github.com/defilantech/LLMKube/commit/0f2d30d6d40b2c04cb695d2513a1ed03ee2c5718))
* **foreman:** honour the target repository's PR template when opening a PR ([#1562](https://github.com/defilantech/LLMKube/issues/1562)) ([5d09e07](https://github.com/defilantech/LLMKube/commit/5d09e078a1bf44866c73c7672cd1e28df5a74ec3))
* **foreman:** mutation-check decision logic (revert the fix, require a test to fail) ([#1578](https://github.com/defilantech/LLMKube/issues/1578)) ([07754f1](https://github.com/defilantech/LLMKube/commit/07754f1c9bf9805eeb2f05e6a376a46551e527db))
* **foreman:** operator-emitted task outcome counters ([#1563](https://github.com/defilantech/LLMKube/issues/1563)) ([2386ad8](https://github.com/defilantech/LLMKube/commit/2386ad8a80641bbab202e57839b3cab127a30f88))
* **foreman:** pre-flight staleness detection for already-addressed issues ([#1577](https://github.com/defilantech/LLMKube/issues/1577)) ([cc9d594](https://github.com/defilantech/LLMKube/commit/cc9d59405454b7845b476413b6375a70c15c4ef6))


### Bug Fixes

* **controller:** AND the arch requirement into nodeAffinity instead of ORing a new term ([#1584](https://github.com/defilantech/LLMKube/issues/1584)) ([4e5e5d4](https://github.com/defilantech/LLMKube/commit/4e5e5d42ea573cb9602f67a1793e0ec74f556ea4))
* **controller:** do not roll over in-flight work when idleness is undetermined ([#1543](https://github.com/defilantech/LLMKube/issues/1543)) ([daba4e1](https://github.com/defilantech/LLMKube/commit/daba4e11c1c6b21b2aac5bc473c84de91b908f1a))
* **controller:** expose --dri-render-gid through the chart and stop defaulting it to the video group ([#1586](https://github.com/defilantech/LLMKube/issues/1586)) ([66029e7](https://github.com/defilantech/LLMKube/commit/66029e7b959537a8a2d28cef19515b2dfaabb7e1))
* **controller:** inject the DRI render GID into Vulkan pod supplementalGroups ([#1569](https://github.com/defilantech/LLMKube/issues/1569)) ([79f8f08](https://github.com/defilantech/LLMKube/commit/79f8f0846c06f72e8873acabb562f12be2ed2bfd))
* **controller:** let draft-mtp accept an optional draftModelRef ([#1547](https://github.com/defilantech/LLMKube/issues/1547)) ([98fd3a0](https://github.com/defilantech/LLMKube/commit/98fd3a0f886f9f9a85dd6d156c1071fc68e116f1))
* **controller:** let ModelTransferHealthy recover after a retried download succeeds ([#1539](https://github.com/defilantech/LLMKube/issues/1539)) ([978f5ee](https://github.com/defilantech/LLMKube/commit/978f5ee7b7875c3b9ed7c9dbdd3f6ef2fced32b6))
* **deps:** bump the Go toolchain to 1.26.6 for two stdlib advisories ([#1534](https://github.com/defilantech/LLMKube/issues/1534)) ([627ca93](https://github.com/defilantech/LLMKube/commit/627ca936dad7db35db8c5419a0d318f8530fe5ee))
* **foreman:** do not let an unavailable diff disable the grounded-finding rail ([#1576](https://github.com/defilantech/LLMKube/issues/1576)) ([812186b](https://github.com/defilantech/LLMKube/commit/812186b5fca0a1eec906adaa749b1a34514d0a7d))
* **foreman:** do not reserve a FleetNode for Job-mode AgenticTasks ([#1558](https://github.com/defilantech/LLMKube/issues/1558)) ([55a1434](https://github.com/defilantech/LLMKube/commit/55a1434408be54e29b71886a6953498ad24b1bb1))
* **foreman:** honour Workload spec.repo for gate, push and PR, not just clone ([#1545](https://github.com/defilantech/LLMKube/issues/1545)) ([d949e3f](https://github.com/defilantech/LLMKube/commit/d949e3f0f82e4d4eb3487eb2c9aab20cd0784ab1))
* **foreman:** let the reviewer author an uncapped PR body via extra.prBody ([#1575](https://github.com/defilantech/LLMKube/issues/1575)) ([827cad8](https://github.com/defilantech/LLMKube/commit/827cad8c32ac05552307eb6b866c60686df1e4fd))
* **foreman:** map test files to their modules in scope-overlap, and dedupe issue file refs ([#1573](https://github.com/defilantech/LLMKube/issues/1573)) ([fa02f25](https://github.com/defilantech/LLMKube/commit/fa02f25cb04b3091eeea0c066d8ee5457a194c26))
* **foreman:** mount the agent's own gate-cache PVC, and honour an empty name ([#1557](https://github.com/defilantech/LLMKube/issues/1557)) ([b09c3ad](https://github.com/defilantech/LLMKube/commit/b09c3ad12677d0dfbc56a2ba83a2bf21592d8ed2))
* **foreman:** remap unsupported emptiness claims to ERROR instead of NO-GO ([#1565](https://github.com/defilantech/LLMKube/issues/1565)) ([ba7e3f9](https://github.com/defilantech/LLMKube/commit/ba7e3f9de9aef81fff9dbefc10ce5e5a93b966a9))
* **foreman:** restore the coder grounding rail's MCP prefix after the [#1527](https://github.com/defilantech/LLMKube/issues/1527) rename ([#1582](https://github.com/defilantech/LLMKube/issues/1582)) ([1b289e6](https://github.com/defilantech/LLMKube/commit/1b289e63cff796749326491bda8c6ac2e45b1078))
* **foreman:** stop Job-mode AgenticTasks orphaning their previous Job on re-dispatch ([#1556](https://github.com/defilantech/LLMKube/issues/1556)) ([32d1d65](https://github.com/defilantech/LLMKube/commit/32d1d6524592e58ddf445ba704db54f7f874b1fa))
* namespace MCP tools with __ so names match the OAI pattern ([#1527](https://github.com/defilantech/LLMKube/issues/1527)) ([1cd05d7](https://github.com/defilantech/LLMKube/commit/1cd05d7c074ddbe71171558468e78d3652ac2f1f))
* omit the issue reference when a task has no issue number ([#1532](https://github.com/defilantech/LLMKube/issues/1532)) ([f881ac3](https://github.com/defilantech/LLMKube/commit/f881ac310cc30c5044bab0470f34931c3d1f2ffc))
* stop discarding a coder's diff when submit_result omits a message ([#1529](https://github.com/defilantech/LLMKube/issues/1529)) ([3cd01ac](https://github.com/defilantech/LLMKube/commit/3cd01ac70f2b0fb3a6634b026248c0032eecb2c9))


### Documentation

* make spec.files discoverable from spec.source for multi-artifact models ([#1540](https://github.com/defilantech/LLMKube/issues/1540)) ([25777da](https://github.com/defilantech/LLMKube/commit/25777da1d00bce365d596fdde39b9eaa4e3da260))

## [0.9.17](https://github.com/defilantech/LLMKube/compare/v0.9.16...v0.9.17) (2026-08-13)


### Features

* **chart:** foreman.crs.namespace — render the CRS ConfigMap where kube-state-metrics can mount it ([#1492](https://github.com/defilantech/LLMKube/issues/1492)) ([5bb8c19](https://github.com/defilantech/LLMKube/commit/5bb8c19c577dce55c502fb2f990b3648bd24a5e9))
* fetch_pull_request: include check-run output (title/summary/text) for failed runs ([#1481](https://github.com/defilantech/LLMKube/issues/1481)) ([#1505](https://github.com/defilantech/LLMKube/issues/1505)) ([e323f32](https://github.com/defilantech/LLMKube/commit/e323f32d18556db91e255ce61123d48b79c077d6))


### Bug Fixes

* **chart:** heartbeat alert uses time(), not the nonexistent time_seconds() ([#1494](https://github.com/defilantech/LLMKube/issues/1494)) ([bf8c1a0](https://github.com/defilantech/LLMKube/commit/bf8c1a034b0209aad030905e2591941a209d63b5))
* **chart:** scope agent Deployment selectors to their pool ([#1524](https://github.com/defilantech/LLMKube/issues/1524)) ([0da2a9e](https://github.com/defilantech/LLMKube/commit/0da2a9ee6f4b4205d6316850c988f4f92cdba1d4))
* detect the scheduler's other wording for an unusable cache volume ([#1513](https://github.com/defilantech/LLMKube/issues/1513)) ([64ee9d7](https://github.com/defilantech/LLMKube/commit/64ee9d7788dc8fe4c17b229c461ac3f7ddae1562))
* EnsurePR treats a closed unmerged PR as satisfied — retried work ends with no PR ([#1476](https://github.com/defilantech/LLMKube/issues/1476)) ([#1507](https://github.com/defilantech/LLMKube/issues/1507)) ([82baff8](https://github.com/defilantech/LLMKube/commit/82baff88362cac188c3b4c68654734eaffa5e9b3))
* extract path refs the extension gate was discarding ([#1516](https://github.com/defilantech/LLMKube/issues/1516)) ([7166920](https://github.com/defilantech/LLMKube/commit/71669204cddcff8f0dd05671c5593403c8e02410))
* **foreman:** bound edit-free resets earned from bash-shaped writes ([#1521](https://github.com/defilantech/LLMKube/issues/1521)) ([41a2829](https://github.com/defilantech/LLMKube/commit/41a282920345b0a5792d68ce6362d5d739b1f15a))
* **foreman:** bound grep match lines so one minified file cannot end a run ([#1488](https://github.com/defilantech/LLMKube/issues/1488)) ([952f8af](https://github.com/defilantech/LLMKube/commit/952f8af1fb2eee2f8918383a40f148c32db82ae0))
* **foreman:** one tool list, so a tool cannot ship unusable again ([#1486](https://github.com/defilantech/LLMKube/issues/1486)) ([e77d7cf](https://github.com/defilantech/LLMKube/commit/e77d7cf3435ac485bd4424b2f6c6c0df80585043))
* **foreman:** reviewers review the change, not the base branch (+ cross-project remote guard) ([#1490](https://github.com/defilantech/LLMKube/issues/1490)) ([0f3fa83](https://github.com/defilantech/LLMKube/commit/0f3fa83f5ce8bdb89d0deb176844de7dc9346195))
* **foreman:** route all three consumers through the provider seams ([#1510](https://github.com/defilantech/LLMKube/issues/1510)) ([79448fc](https://github.com/defilantech/LLMKube/commit/79448fca464c3377fc89685db8850b28b5d82a4d))
* **modelpool:** guard the nil HTTPClient that panics every swap ([#1485](https://github.com/defilantech/LLMKube/issues/1485)) ([dc3fa50](https://github.com/defilantech/LLMKube/commit/dc3fa50faa2d5bc8eb38b11e5c6548acffbb86f5))
* name the cause when a model cache PV can never bind ([#1511](https://github.com/defilantech/LLMKube/issues/1511)) ([772c99d](https://github.com/defilantech/LLMKube/commit/772c99db80580d2b5a3db56536c600ce21dd70c2))
* normalizeContainers strips operator-owned SecurityContext fields before drift comparison ([#1462](https://github.com/defilantech/LLMKube/issues/1462)) ([#1506](https://github.com/defilantech/LLMKube/issues/1506)) ([8d291ca](https://github.com/defilantech/LLMKube/commit/8d291ca2ca36fbcb0d06ef587c30dce88b86b96f))
* **operator:** apply nodeSelector and tolerations to non-GPU services ([#1504](https://github.com/defilantech/LLMKube/issues/1504)) ([dc3bac3](https://github.com/defilantech/LLMKube/commit/dc3bac3a7476dbe05fae8d90daab30655a880eee))
* populate status.size and status.gguf for s3:// model sources ([#1522](https://github.com/defilantech/LLMKube/issues/1522)) ([69a76fd](https://github.com/defilantech/LLMKube/commit/69a76fdd9ff4d10c3e7c563382b12c2bd633bf05))
* **router-proxy:** honour 0 as disable, pin the metrics port in tests, refresh the dashboard catalog ([#1519](https://github.com/defilantech/LLMKube/issues/1519)) ([774e0b9](https://github.com/defilantech/LLMKube/commit/774e0b95865668fc422192575c4fc7b19279e90c))
* **router-proxy:** reject colliding listener addresses at startup ([#1518](https://github.com/defilantech/LLMKube/issues/1518)) ([fc49a5d](https://github.com/defilantech/LLMKube/commit/fc49a5d2c3c0deed376e5fe62d3ef625f8eb07c3))
* surface the unbindable-cache diagnosis instead of dropping it ([#1512](https://github.com/defilantech/LLMKube/issues/1512)) ([03c0f17](https://github.com/defilantech/LLMKube/commit/03c0f179dd507cecb9a707f440ddbf007815904a))


### Documentation

* **foreman:** refresh model compatibility from what the fleet has proven ([#1483](https://github.com/defilantech/LLMKube/issues/1483)) ([8ccdbee](https://github.com/defilantech/LLMKube/commit/8ccdbee27c8cf2cfc1352e62094e5aa3d48ddec6))
* how to recognise a cache volume the provisioner never stamped ([#1514](https://github.com/defilantech/LLMKube/issues/1514)) ([12d59c2](https://github.com/defilantech/LLMKube/commit/12d59c2f62629ee636ae83bd6853e378aca5abae))
* **operations:** document ModelPool in the GPU-sharing guide ([#1508](https://github.com/defilantech/LLMKube/issues/1508)) ([c2c3a84](https://github.com/defilantech/LLMKube/commit/c2c3a8406434b133e9855b00e17d40793af7cc6a))

## [0.9.16](https://github.com/defilantech/LLMKube/compare/v0.9.15...v0.9.16) (2026-08-10)


### Features

* **chart:** PodMonitor for router-proxy metrics ([#1473](https://github.com/defilantech/LLMKube/issues/1473)) ([fd7c640](https://github.com/defilantech/LLMKube/commit/fd7c6404fe30b2da37170c43ab04e047488a0640))
* **foreman:** advisory two-site parity signal in the coder gate ([#1456](https://github.com/defilantech/LLMKube/issues/1456)) ([944f90d](https://github.com/defilantech/LLMKube/commit/944f90d85aafa89a3e5302c38eda025901968a49))
* **foreman:** image input, so a vision-capable coder can see what it rendered ([#1471](https://github.com/defilantech/LLMKube/issues/1471)) ([6c122be](https://github.com/defilantech/LLMKube/commit/6c122bea5d77f1ffca975890c9d1ae6faa461321))
* **foreman:** read-only fetch_pull_request tool ([#1458](https://github.com/defilantech/LLMKube/issues/1458)) ([7f4910b](https://github.com/defilantech/LLMKube/commit/7f4910b83f6dafcfcf5a1b49b04de49f3afe7db7))
* **modelpool:** cross-pod sticky model swapping on a shared GPU slot ([#1393](https://github.com/defilantech/LLMKube/issues/1393)) ([ba7777d](https://github.com/defilantech/LLMKube/commit/ba7777d42d1b8e03f3ddea8e8cdf0f11ffd3ae8d))
* **router-proxy:** expose llmkube_router_* metrics on a dedicated listener ([#1457](https://github.com/defilantech/LLMKube/issues/1457)) ([ca3730d](https://github.com/defilantech/LLMKube/commit/ca3730d1453edd451a235fec369bb32aa359af2d))


### Bug Fixes

* **controller:** make the custom CA additive to the system trust store ([#1469](https://github.com/defilantech/LLMKube/issues/1469)) ([d490059](https://github.com/defilantech/LLMKube/commit/d490059f8b64113fd70284f43b07373ba52e56ab))
* **controller:** stage files and mmproj from an s3:// object store ([#1475](https://github.com/defilantech/LLMKube/issues/1475)) ([769b60d](https://github.com/defilantech/LLMKube/commit/769b60d22dd3772f6d86a0c6ff5a40a007a079a8))
* **dashboard:** AMD dashboard vendor hygiene — remove runtime-agnostic llama.cpp panels, standardize on DS_PROMETHEUS ([#1446](https://github.com/defilantech/LLMKube/issues/1446)) ([c6c0670](https://github.com/defilantech/LLMKube/commit/c6c06706f8df0f12c4c48ea2d2eebe9137a4f63e))
* **dashboard:** retarget amd-gpu-observability off amdgpu_*-only queries ([#1474](https://github.com/defilantech/LLMKube/issues/1474)) ([a02e8e8](https://github.com/defilantech/LLMKube/commit/a02e8e84ae0f22c914ae5f5793db4879dca46312))

## [0.9.15](https://github.com/defilantech/LLMKube/compare/v0.9.14...v0.9.15) (2026-08-08)


### Features

* **chart:** expose --ca-cert-configmap as controllerManager.caCertConfigMap ([#1440](https://github.com/defilantech/LLMKube/issues/1440)) ([606c7f9](https://github.com/defilantech/LLMKube/commit/606c7f9393a412e9553e93ff3fde862bded1773d))
* **controller:** diagnose CUDA driver/runtime mismatch from crashed pods ([#1425](https://github.com/defilantech/LLMKube/issues/1425)) ([06670f9](https://github.com/defilantech/LLMKube/commit/06670f9905664ad9ae0f7f40a04139da9cf9c1cc))
* **controller:** diagnose model-transfer failures from init containers ([#1463](https://github.com/defilantech/LLMKube/issues/1463)) ([a092de3](https://github.com/defilantech/LLMKube/commit/a092de318b6cf959af6cec44c194e5272ccb6b88))
* **foreman:** advisory gate for command-string changes tested only by shape ([#1421](https://github.com/defilantech/LLMKube/issues/1421)) ([b580e18](https://github.com/defilantech/LLMKube/commit/b580e18803f3ed6d1660c5d81e324290f6b795df))
* **inferenceservice:** add spec.modelCache.persistence for an ephemeral model cache ([#1452](https://github.com/defilantech/LLMKube/issues/1452)) ([c4ae7ee](https://github.com/defilantech/LLMKube/commit/c4ae7ee6e5ffd3f7bdd9463891e3f959b57a0f5c))


### Bug Fixes

* **api:** reject unservable speculativeDecoding type draft at admission ([#1455](https://github.com/defilantech/LLMKube/issues/1455)) ([5d3ab73](https://github.com/defilantech/LLMKube/commit/5d3ab73b3396046aedfd0f26a262de807164c534))
* **chart:** default the router-proxy image tag to the chart appVersion ([#1431](https://github.com/defilantech/LLMKube/issues/1431)) ([3e07b81](https://github.com/defilantech/LLMKube/commit/3e07b814f07bb954acfb446419d5e9ecbcb2496c))
* **controller:** clean up orphaned .tmp files from interrupted model transfers ([#1459](https://github.com/defilantech/LLMKube/issues/1459)) ([2f453d6](https://github.com/defilantech/LLMKube/commit/2f453d621279c787fa3592020901120e93ed36d6))
* **controller:** emit draft-simple for speculativeDecoding type draft ([#1417](https://github.com/defilantech/LLMKube/issues/1417)) ([ccccd02](https://github.com/defilantech/LLMKube/commit/ccccd0203f0b0e3a76732f52aeb2b7bbf458a772))
* **controller:** publish model downloads atomically so an interrupted transfer is never cached ([#1432](https://github.com/defilantech/LLMKube/issues/1432)) ([206b6c3](https://github.com/defilantech/LLMKube/commit/206b6c3c56d98b03377242ec86f000d9a9315803))
* **controller:** route s3:// model sources to the runtime-resolved path ([#1450](https://github.com/defilantech/LLMKube/issues/1450)) ([f054960](https://github.com/defilantech/LLMKube/commit/f0549605b029783fb2095d205a990d69c0bd6a7c))
* **controller:** set TerminationMessagePolicy on generated init containers ([#1460](https://github.com/defilantech/LLMKube/issues/1460)) ([bc732b3](https://github.com/defilantech/LLMKube/commit/bc732b3afd5ce931360efd1ce4d625ae61975643))
* **dashboard:** select the latency success series by le!="" so llmkube-slo error-budget panels render for any threshold ([#1444](https://github.com/defilantech/LLMKube/issues/1444)) ([d381112](https://github.com/defilantech/LLMKube/commit/d381112c63930d92f305d7bd942b97205266d2be))
* **foreman:** add chart validation to the coder gate, and install helm so it can run ([#1442](https://github.com/defilantech/LLMKube/issues/1442)) ([b26c6ae](https://github.com/defilantech/LLMKube/commit/b26c6ae11a26b9e5567524680621ef8e63714a24))
* **foreman:** detect assertion-value churn in the test-dilution gate ([#1416](https://github.com/defilantech/LLMKube/issues/1416)) ([b53df14](https://github.com/defilantech/LLMKube/commit/b53df14d95652647c10b0f32e4b7425efb69435c))
* **foreman:** preserve the coder Job name's uniqueness suffix on truncation ([#1412](https://github.com/defilantech/LLMKube/issues/1412)) ([929f0a8](https://github.com/defilantech/LLMKube/commit/929f0a8795e8ad3070b3717e130aea9d8a88e4a0))
* ground the PR body summary against the branch diff ([#1448](https://github.com/defilantech/LLMKube/issues/1448)) ([6f24527](https://github.com/defilantech/LLMKube/commit/6f2452743f0f30168a3f00de8db25f63d36170e5))
* **metrics:** correct the AMD doc's metric contract and guard prose docs ([#1420](https://github.com/defilantech/LLMKube/issues/1420)) ([36631a9](https://github.com/defilantech/LLMKube/commit/36631a914a412caa13bf9a7741028cfdc10c9f74))
* **runtime:** disable the llama.cpp prompt cache for embedding and rerank ([#1413](https://github.com/defilantech/LLMKube/issues/1413)) ([407de59](https://github.com/defilantech/LLMKube/commit/407de59a8efa5cef8eb060d83ac5faab37bb4bcc))


### Documentation

* **b200:** record GB10 partial-proxy reachability and why NVLink/MIG/sm_100 stay gated ([#1422](https://github.com/defilantech/LLMKube/issues/1422)) ([e6ab2e9](https://github.com/defilantech/LLMKube/commit/e6ab2e9d0d8220add604230ffb527ff7b1660a88))
* **chart:** dashboard datasources examples must use the datasource UID, not its display name ([#1433](https://github.com/defilantech/LLMKube/issues/1433)) ([a57d499](https://github.com/defilantech/LLMKube/commit/a57d499fcbc3261feccb31148f6fb3796a751db0))

## [0.9.14](https://github.com/defilantech/LLMKube/compare/v0.9.13...v0.9.14) (2026-08-05)


### Features

* **api:** add mxfp4 quantization and correct Blackwell runtime reality ([#1381](https://github.com/defilantech/LLMKube/issues/1381)) ([382af35](https://github.com/defilantech/LLMKube/commit/382af35ffee1d600b6bc05db0fb580607241a4d1))
* **controller:** opt-in Prometheus scrape annotations on inference pods ([#1366](https://github.com/defilantech/LLMKube/issues/1366)) ([2e8f8a8](https://github.com/defilantech/LLMKube/commit/2e8f8a8c8c122db46b67ede960152f0d80ff8590))
* **dashboards:** add a llama.cpp runtime dashboard ([#1371](https://github.com/defilantech/LLMKube/issues/1371)) ([5fedb88](https://github.com/defilantech/LLMKube/commit/5fedb88e6bbba1e7a4d827c13538a362debeb382))
* **dashboards:** add an operator-health row to llmkube-inference ([#1369](https://github.com/defilantech/LLMKube/issues/1369)) ([ee5145b](https://github.com/defilantech/LLMKube/commit/ee5145bc6bb57b7fb2dc686d3fccd09fa15d8ed6))
* **dashboards:** SGLang queue-wait, stage latency, token mix and HiCache L3 panels ([#1370](https://github.com/defilantech/LLMKube/issues/1370)) ([d1a57ca](https://github.com/defilantech/LLMKube/commit/d1a57cab65abbeea23dd841da768360e01128e05))
* **observability:** AMD GPU tier — amdgpu-exporter DaemonSet, metric contract, dashboard reconcile ([#1354](https://github.com/defilantech/LLMKube/issues/1354)) ([a9e560f](https://github.com/defilantech/LLMKube/commit/a9e560f4fbd989cddf7dff1aa45184652150538e))


### Bug Fixes

* **chart:** correct stale Blackwell platform floors (R570 is EOL) ([#1380](https://github.com/defilantech/LLMKube/issues/1380)) ([445664e](https://github.com/defilantech/LLMKube/commit/445664e907bc8d5e7e0a0b8bb6646706c39f82c6))
* **chart:** make GPU alerts exporter-agnostic instead of DCGM-only ([#1372](https://github.com/defilantech/LLMKube/issues/1372)) ([402a686](https://github.com/defilantech/LLMKube/commit/402a6865e3863294d0aa779d58a8a98ddb83e80c))
* **controller:** correct the speculative-decoding draft flag and dedupe --metrics ([#1392](https://github.com/defilantech/LLMKube/issues/1392)) ([48d7d49](https://github.com/defilantech/LLMKube/commit/48d7d49a61c74a90b897eb273ab9aaebe21c2365))
* **controller:** skip model-cache PVC for pvc:// sources ([#1363](https://github.com/defilantech/LLMKube/issues/1363)) ([9ec0bf9](https://github.com/defilantech/LLMKube/commit/9ec0bf972fcf6f8bf228e40a844ee95f8b996ddb))
* **foreman:** fail loudly when a revision's prior attempt cannot be restored ([#1365](https://github.com/defilantech/LLMKube/issues/1365)) ([b9b7685](https://github.com/defilantech/LLMKube/commit/b9b76857e2ef281ad8a6387a74c5f42e2b7eaad1))
* **foreman:** run the coder gate's Go checks with GOTOOLCHAIN=auto ([#1389](https://github.com/defilantech/LLMKube/issues/1389)) ([ce828dd](https://github.com/defilantech/LLMKube/commit/ce828dd6baeb2039dc15b2be8afebada48d3e285))
* **router:** apply external.model as modelNameOverride on backendRefs ([#1398](https://github.com/defilantech/LLMKube/issues/1398)) ([847b14d](https://github.com/defilantech/LLMKube/commit/847b14d7da7c8fb4cd19aca68dea1af0db047918))
* **router:** compile external backends in the Gateway data plane ([#1396](https://github.com/defilantech/LLMKube/issues/1396)) ([5045dd0](https://github.com/defilantech/LLMKube/commit/5045dd033b732544e1fdb4e83f443766fa6453f7))
* **router:** rewrite body.model for external backends via bodyMutation ([#1401](https://github.com/defilantech/LLMKube/issues/1401)) ([2fc6992](https://github.com/defilantech/LLMKube/commit/2fc69923e7f4309958302fc76973e0064eb24d18))
* **router:** surface a gateway reconcile failure as a Warning Event ([#1400](https://github.com/defilantech/LLMKube/issues/1400)) ([4145a67](https://github.com/defilantech/LLMKube/commit/4145a678e76653555de5b4bc749fcecbb94c4af4))
* **router:** use the non-deprecated events API for the gateway recorder ([#1409](https://github.com/defilantech/LLMKube/issues/1409)) ([435dd72](https://github.com/defilantech/LLMKube/commit/435dd7218f6b48b11ae083449e3bf29e4e92c193))
* skip GitHub auth and repo clone for freeform tasks without a repo ([#1350](https://github.com/defilantech/LLMKube/issues/1350)) ([c1d0cc1](https://github.com/defilantech/LLMKube/commit/c1d0cc1611c87ee040453e32cf13a6cce800577c))
* stop wasted-turn context ballooning on max_tokens truncation ([#1352](https://github.com/defilantech/LLMKube/issues/1352)) ([eaac3ef](https://github.com/defilantech/LLMKube/commit/eaac3efbe1a8b1b290f7c828cdf8776ebcdf128d))
* **test:** make t.Fatal terminality explicit for staticcheck SA5011 ([#1410](https://github.com/defilantech/LLMKube/issues/1410)) ([7cf58c7](https://github.com/defilantech/LLMKube/commit/7cf58c781188d58465caa6d12bc0b487a396127b))


### Reverts

* remove the inert model-rewrite paths for external backends ([#1402](https://github.com/defilantech/LLMKube/issues/1402)) ([422b9ef](https://github.com/defilantech/LLMKube/commit/422b9ef6f679e4bbdb3ab5abefbaeefec14f18ee))


### Documentation

* add observability maintainer ([#1407](https://github.com/defilantech/LLMKube/issues/1407)) ([3fb54e2](https://github.com/defilantech/LLMKube/commit/3fb54e296040de8f323e0a91a83b61be9933d3c1))
* fix autoscaling guide to use a metric llama.cpp actually exports ([#1386](https://github.com/defilantech/LLMKube/issues/1386)) ([bc3fca2](https://github.com/defilantech/LLMKube/commit/bc3fca237ff938d91d0b6bf046f43838d2ebe29d))

## [0.9.13](https://github.com/defilantech/LLMKube/compare/v0.9.12...v0.9.13) (2026-07-29)


### Features

* **chart:** template Grafana dashboards, publishing runtime ones only while their runtime serves ([#1267](https://github.com/defilantech/LLMKube/issues/1267)) ([c2d56b7](https://github.com/defilantech/LLMKube/commit/c2d56b7d31746726e5dc79e2f4ce5f94b6452560))
* **foreman:** test-dilution advisory for the coder gate ([#1332](https://github.com/defilantech/LLMKube/issues/1332)) ([#1337](https://github.com/defilantech/LLMKube/issues/1337)) ([43a30fc](https://github.com/defilantech/LLMKube/commit/43a30fc68f7d1729c131ae4e7e4ba8cbb662dd1b))


### Bug Fixes

* **controller:** append TGI extraArgs once, not four times ([#1306](https://github.com/defilantech/LLMKube/issues/1306)) ([6d675f2](https://github.com/defilantech/LLMKube/commit/6d675f23f758da6eb6168e1786b5ff07598cbdac))
* **controller:** Available goes False when no replicas are ready ([#1304](https://github.com/defilantech/LLMKube/issues/1304)) ([f3bd243](https://github.com/defilantech/LLMKube/commit/f3bd2435f3d43e84ad7cb455df04ee6f89000038))
* **controller:** charge GPUQuota by the resolved GPU count, closing the Model-declared-count bypass ([#1324](https://github.com/defilantech/LLMKube/issues/1324)) ([e052229](https://github.com/defilantech/LLMKube/commit/e0522294a8ec499ca10d49f4bb89bebb74ab69fa))
* **controller:** cpu-offload verify advisory, parallelism validation, and a sample that actually runs ([#1321](https://github.com/defilantech/LLMKube/issues/1321)) ([9740dad](https://github.com/defilantech/LLMKube/commit/9740dade9e6f5fcaf790ec5c8349f6452ffba260))
* **controller:** gate HPA scale-up by GPUQuota via maxReplicas accounting ([#1311](https://github.com/defilantech/LLMKube/issues/1311)) ([#1334](https://github.com/defilantech/LLMKube/issues/1334)) ([dcefc45](https://github.com/defilantech/LLMKube/commit/dcefc450049812531e8203334a3dd8939902f25c))
* **controller:** recognise huggingface.co URL sources as HF repos, not single-file downloads ([#1322](https://github.com/defilantech/LLMKube/issues/1322)) ([#1325](https://github.com/defilantech/LLMKube/issues/1325)) ([36fc79f](https://github.com/defilantech/LLMKube/commit/36fc79f14e40cb9671d2ae8e71cd3012f6c3ffd8))
* **controller:** revalidate model cache via HEAD + Content-Length, atomic download ([#1309](https://github.com/defilantech/LLMKube/issues/1309)) ([#1326](https://github.com/defilantech/LLMKube/issues/1326)) ([3e86988](https://github.com/defilantech/LLMKube/commit/3e86988d951e825e25d73343c0e4c2f9e16b499a))
* **foreman:** accept multi-segment repo slugs (GitLab subgroups, nested Forgejo orgs) ([#1299](https://github.com/defilantech/LLMKube/issues/1299)) ([#1341](https://github.com/defilantech/LLMKube/issues/1341)) ([1b7c47a](https://github.com/defilantech/LLMKube/commit/1b7c47ae63828bea4ab93038dcf65785c2a1a346))
* **foreman:** auto-apply gofmt in the coder gate instead of failing the coder ([#1327](https://github.com/defilantech/LLMKube/issues/1327)) ([#1333](https://github.com/defilantech/LLMKube/issues/1333)) ([954c67b](https://github.com/defilantech/LLMKube/commit/954c67bd56764436727036e00446fe4969b0e8ec))
* **foreman:** do not downgrade a mixed footprint whose classes are all self-GO ([#1342](https://github.com/defilantech/LLMKube/issues/1342)) ([#1344](https://github.com/defilantech/LLMKube/issues/1344)) ([d7c6569](https://github.com/defilantech/LLMKube/commit/d7c656968064c5c9c3c6390c720f9e60a746a073))
* **foreman:** make coder self-gate diff-aware, skip Go tier on non-Go diffs ([#1292](https://github.com/defilantech/LLMKube/issues/1292)) ([#1336](https://github.com/defilantech/LLMKube/issues/1336)) ([9f4acef](https://github.com/defilantech/LLMKube/commit/9f4acef6a39742894f0ba434d48c3e116b02bc50))
* **foreman:** ParseRepo delegates to the shared codehost slug validator ([#1343](https://github.com/defilantech/LLMKube/issues/1343)) ([#1345](https://github.com/defilantech/LLMKube/issues/1345)) ([ae2dfc2](https://github.com/defilantech/LLMKube/commit/ae2dfc2ed7f2d130a12d9e6364f5e7ed03f70f11))
* **foreman:** record IsError on MCP transport failures ([#1330](https://github.com/defilantech/LLMKube/issues/1330)) ([#1335](https://github.com/defilantech/LLMKube/issues/1335)) ([c42f873](https://github.com/defilantech/LLMKube/commit/c42f87316e667c80753401089ad20a00f1150214))
* **foreman:** split git committer identity from author for human DCO sign-off ([#1323](https://github.com/defilantech/LLMKube/issues/1323)) ([44ef09f](https://github.com/defilantech/LLMKube/commit/44ef09fddeaa5d89200ad145f4d2c592dcdb2f10))
* **foreman:** test-presence accepts behavioral coverage of unexported helpers ([#1329](https://github.com/defilantech/LLMKube/issues/1329)) ([#1340](https://github.com/defilantech/LLMKube/issues/1340)) ([f1aea17](https://github.com/defilantech/LLMKube/commit/f1aea178e3d05487f4dee5e42202b8ce555cb448))


### Documentation

* **api:** correct MemoryLimitGiB doc, it is quota-accounting only with no runtime enforcement ([#1312](https://github.com/defilantech/LLMKube/issues/1312)) ([#1339](https://github.com/defilantech/LLMKube/issues/1339)) ([90e6ca3](https://github.com/defilantech/LLMKube/commit/90e6ca38228f89e6818db8bb0b5312409ed8637a))
* **api:** stop the GPU-memory fields implying enforcement that does not exist ([#1314](https://github.com/defilantech/LLMKube/issues/1314)) ([8660c85](https://github.com/defilantech/LLMKube/commit/8660c85d047965445d668bea8e77e691048fea2a))
* **foreman:** replace em dash with colon in README heading ([#1296](https://github.com/defilantech/LLMKube/issues/1296)) ([8586a37](https://github.com/defilantech/LLMKube/commit/8586a377eaa15bd3142ba5a00226d8bcc5fbf250))
* **multi-tenancy:** document GPUQuota is off by default + opt-in/Kueue/HPA/placement notes ([#1313](https://github.com/defilantech/LLMKube/issues/1313)) ([#1338](https://github.com/defilantech/LLMKube/issues/1338)) ([3081897](https://github.com/defilantech/LLMKube/commit/3081897bca396918f67cad7b7ea0823ad7444be2))

## [0.9.12](https://github.com/defilantech/LLMKube/compare/v0.9.11...v0.9.12) (2026-07-26)


### Features

* add --prompt-depth-sweep to benchmark command ([#1280](https://github.com/defilantech/LLMKube/issues/1280)) ([eb511f9](https://github.com/defilantech/LLMKube/commit/eb511f93fec92bbe1520981f9cb186e65abae8c9))
* **foreman:** support chat_template_kwargs on agent chat requests ([#1285](https://github.com/defilantech/LLMKube/issues/1285)) ([1028335](https://github.com/defilantech/LLMKube/commit/102833581be53fdcc56b0ee5f28b62f17e8fe599))
* **grafana:** add SGLang and vLLM runtime dashboards ([#1266](https://github.com/defilantech/LLMKube/issues/1266)) ([07f340a](https://github.com/defilantech/LLMKube/commit/07f340acda8b0035be4190eea5c50dffbb3e5f0c))
* **grafana:** union llama.cpp, sglang and vLLM metrics on the inference dashboard ([#1248](https://github.com/defilantech/LLMKube/issues/1248)) ([7cb226b](https://github.com/defilantech/LLMKube/commit/7cb226b3fce501d68e1e89756e0c61c9091cb397))
* **hack:** spine probes for models given repo access ([#1274](https://github.com/defilantech/LLMKube/issues/1274)) ([b7b3d9b](https://github.com/defilantech/LLMKube/commit/b7b3d9b9612c7587f4a2aed1bd32c95849c97343))


### Bug Fixes

* Available condition reflects Stopped and Suspended phases ([#1273](https://github.com/defilantech/LLMKube/issues/1273)) ([208bd79](https://github.com/defilantech/LLMKube/commit/208bd795cd093068efd163ee3d2cd0cd616de79d))
* disable llama.cpp prompt cache in benchmark requests ([#1272](https://github.com/defilantech/LLMKube/issues/1272)) ([eaa61ad](https://github.com/defilantech/LLMKube/commit/eaa61ad79607e5d239a63fac728a4962b324cb98))
* **foreman:** apply the empty-assistant guard to the preserved truncated turn ([#1282](https://github.com/defilantech/LLMKube/issues/1282)) ([b1f51cc](https://github.com/defilantech/LLMKube/commit/b1f51cc181d4028c1a2effc4f95bb4fb28ec6900))
* **foreman:** hold the session compaction drop point steady across turns ([#1287](https://github.com/defilantech/LLMKube/issues/1287)) ([febcb2a](https://github.com/defilantech/LLMKube/commit/febcb2a75945471167231b7e9e3b1daf6bd10163))
* **foreman:** three first-run failures on a clean cluster ([#1295](https://github.com/defilantech/LLMKube/issues/1295)) ([5ca3e64](https://github.com/defilantech/LLMKube/commit/5ca3e64d26647501db0c104b26918c5b6a8a2f97))
* **gate:** check non-Go changes against the shared merge-base, not HEAD~1 ([#1284](https://github.com/defilantech/LLMKube/issues/1284)) ([6940033](https://github.com/defilantech/LLMKube/commit/6940033fc9eb6b8448a7cc09919eff695428bb9e))
* **spine-probes:** restore --max-tokens and the 'none' ablation arm ([#1278](https://github.com/defilantech/LLMKube/issues/1278)) ([9493201](https://github.com/defilantech/LLMKube/commit/94932012939c5ea9bba404faae5e7da2609a0150))


### Documentation

* **foreman:** fix AgenticTask names in minimal example ([#1290](https://github.com/defilantech/LLMKube/issues/1290)) ([7659f29](https://github.com/defilantech/LLMKube/commit/7659f295cd95d60b6716c0f566ecfa667156212d))

## [0.9.11](https://github.com/defilantech/LLMKube/compare/v0.9.10...v0.9.11) (2026-07-24)


### Features

* cache prep subcommand with direct chown/chmod syscalls ([#890](https://github.com/defilantech/LLMKube/issues/890) item 3) ([#1258](https://github.com/defilantech/LLMKube/issues/1258)) ([bde1a87](https://github.com/defilantech/LLMKube/commit/bde1a87ecaeee6ea4cadecc7612942ed706fe1cd))
* **charts/foreman:** expose the agent --accelerator flag ([#1242](https://github.com/defilantech/LLMKube/issues/1242)) ([#1261](https://github.com/defilantech/LLMKube/issues/1261)) ([a39fd71](https://github.com/defilantech/LLMKube/commit/a39fd719791a528c79f96d2275d5967d871f328e))
* declarative bindAddress on InferenceService ([#1240](https://github.com/defilantech/LLMKube/issues/1240)) ([#1247](https://github.com/defilantech/LLMKube/issues/1247)) ([bf01598](https://github.com/defilantech/LLMKube/commit/bf01598d4dbd9583cf28d072307d05369eeb2281))
* **federation:** FederatedCluster registry + fleet status rollup ([#1234](https://github.com/defilantech/LLMKube/issues/1234), [#1235](https://github.com/defilantech/LLMKube/issues/1235)) ([#1241](https://github.com/defilantech/LLMKube/issues/1241)) ([1b5bf08](https://github.com/defilantech/LLMKube/commit/1b5bf08f37f5c4b531642f6a205da1fc534f761d))
* **foreman:** tiered str_replace matching (exact, trailing-ws, uniform-indent) ([#1231](https://github.com/defilantech/LLMKube/issues/1231)) ([0372e24](https://github.com/defilantech/LLMKube/commit/0372e2425fbf2431d0fa20a2f7f02c07a69e7f9c))
* **grafana:** chart the InferenceService metrics with no panel ([#1245](https://github.com/defilantech/LLMKube/issues/1245)) ([a5ce923](https://github.com/defilantech/LLMKube/commit/a5ce92340fa94fe9ec08edbd41147836898221a0))
* Kueue prerequisites: spec.suspend, GPUQuota deferral, pkg/apiutil GPU mapping ([#1254](https://github.com/defilantech/LLMKube/issues/1254)) ([c95e06f](https://github.com/defilantech/LLMKube/commit/c95e06f0ddf1a86f1e867c65ce30a63331e7a709))
* **metrics:** publish operator state metrics from observed state ([#1229](https://github.com/defilantech/LLMKube/issues/1229)) ([5db0915](https://github.com/defilantech/LLMKube/commit/5db09158d58fd700af6748b1c3198580af264410))
* prefetch Model artifacts into the shared cache without an InferenceService ([#1218](https://github.com/defilantech/LLMKube/issues/1218)) ([7c1161b](https://github.com/defilantech/LLMKube/commit/7c1161b819eeafebf91140e9b28cee1f594497b8))


### Bug Fixes

* **chart:** make PrometheusRule select the chart's own scrape targets ([#1239](https://github.com/defilantech/LLMKube/issues/1239)) ([ffc697a](https://github.com/defilantech/LLMKube/commit/ffc697a744898c1513a10d4164f93c393489b28f))
* delete GPUQuota metric series when the CR is deleted ([#1230](https://github.com/defilantech/LLMKube/issues/1230)) ([#1246](https://github.com/defilantech/LLMKube/issues/1246)) ([1f58c3c](https://github.com/defilantech/LLMKube/commit/1f58c3c86a03d6486a857cfaa49a8c6572f727c2))
* **foreman:** edits disarm a nudged RepeatedToolCall hash ([#1215](https://github.com/defilantech/LLMKube/issues/1215)) ([#1216](https://github.com/defilantech/LLMKube/issues/1216)) ([60df2ad](https://github.com/defilantech/LLMKube/commit/60df2ade6879cc5d154ade41185de7b1a51e992d))
* gate bite check reverts to the upstream merge-base, never the fork tip ([#1260](https://github.com/defilantech/LLMKube/issues/1260)) ([8a6928f](https://github.com/defilantech/LLMKube/commit/8a6928ffc08ee64d126129bf12cd722b01b55080))
* **grafana:** delete dashboard panels for metrics nothing emits ([#1244](https://github.com/defilantech/LLMKube/issues/1244)) ([9c586d9](https://github.com/defilantech/LLMKube/commit/9c586d9458fa85a338d0fc316e1270b4bbc9e00b))
* **metrics:** report GPU queue depth per namespace ([#1243](https://github.com/defilantech/LLMKube/issues/1243)) ([5779c05](https://github.com/defilantech/LLMKube/commit/5779c05e7dfd98d5f24acc2cbfab44301c08b0b4))
* recycle inference pods without invalid deadlines ([#1232](https://github.com/defilantech/LLMKube/issues/1232)) ([0b716d7](https://github.com/defilantech/LLMKube/commit/0b716d7510cc9bfb172e37f5b6c1c3075a32c524))
* waitForIdle proceeds past crashlooping pods; truthful deferral reason on mixed state ([#1250](https://github.com/defilantech/LLMKube/issues/1250)) ([#1262](https://github.com/defilantech/LLMKube/issues/1262)) ([88c87f9](https://github.com/defilantech/LLMKube/commit/88c87f9770f7e1c2d5026e52c768841a35e07b8c))


### Documentation

* envtest test-craft guide (status subresource, probe stubs, asset hygiene) ([#1263](https://github.com/defilantech/LLMKube/issues/1263)) ([#1264](https://github.com/defilantech/LLMKube/issues/1264)) ([ea4eee6](https://github.com/defilantech/LLMKube/commit/ea4eee66633053f75789988b94ab736cc5508a59))

## [0.9.10](https://github.com/defilantech/LLMKube/compare/v0.9.9...v0.9.10) (2026-07-22)


### Features

* **grafana:** window-suffix variable so the SLO dashboard works for non-default windows ([#1148](https://github.com/defilantech/LLMKube/issues/1148)) ([#1211](https://github.com/defilantech/LLMKube/issues/1211)) ([8f7b70e](https://github.com/defilantech/LLMKube/commit/8f7b70e98fa1dc24715ace680bd0cc8d11ddc3ef))


### Bug Fixes

* **deps:** bump google.golang.org/grpc to v1.82.1 (GHSA-hrxh-6v49-42gf) ([#1212](https://github.com/defilantech/LLMKube/issues/1212)) ([188d8eb](https://github.com/defilantech/LLMKube/commit/188d8eb04e08fd7f608c54b683e8bcbdd3cb74b3))
* **foreman:** preserve the in-pod outcome envelope across the coder Job hop ([#1077](https://github.com/defilantech/LLMKube/issues/1077)) ([#1210](https://github.com/defilantech/LLMKube/issues/1210)) ([6ed7edf](https://github.com/defilantech/LLMKube/commit/6ed7edf1a4bd54ea2aaf88b6e7fec3051ab88fa3))

## [0.9.9](https://github.com/defilantech/LLMKube/compare/v0.9.8...v0.9.9) (2026-07-22)


### Features

* **api:** vendor-neutral gpuSharing tiers on InferenceService ([#1196](https://github.com/defilantech/LLMKube/issues/1196) stories 1+2) ([#1199](https://github.com/defilantech/LLMKube/issues/1199)) ([6cbd1fd](https://github.com/defilantech/LLMKube/commit/6cbd1fd7a8fd446783d0ed37f9b1955e5fbd8290))
* **chart:** gpuSharing pool + VRAM values wired to operator flags ([#1196](https://github.com/defilantech/LLMKube/issues/1196) story 3) ([#1205](https://github.com/defilantech/LLMKube/issues/1205)) ([95eed30](https://github.com/defilantech/LLMKube/commit/95eed30e9ab67150779ff6b1523249a94b804f17))
* **controller:** bound InferenceService pod lifetime via maxPodLifetimeSeconds ([#1182](https://github.com/defilantech/LLMKube/issues/1182)) ([3b39ee9](https://github.com/defilantech/LLMKube/commit/3b39ee9d59c5745315aedbaecc7c0804127e5118))
* **foreman:** make the verify gate optional in the issue-batch decomposition ([#1166](https://github.com/defilantech/LLMKube/issues/1166)) ([e4e49aa](https://github.com/defilantech/LLMKube/commit/e4e49aa34e8809947679cd6bfe9b08964637aa20))
* **metrics:** emit GPUQuota usage + admission-denial metrics ([#416](https://github.com/defilantech/LLMKube/issues/416)) ([#1193](https://github.com/defilantech/LLMKube/issues/1193)) ([dad2687](https://github.com/defilantech/LLMKube/commit/dad2687ec4b4f0c86407fe58993d8ff5e4374c04))
* **quota:** VRAM-based GPUQuota accounting from the gpuSharing tier ([#1196](https://github.com/defilantech/LLMKube/issues/1196) story 4) ([#1200](https://github.com/defilantech/LLMKube/issues/1200)) ([2c9000c](https://github.com/defilantech/LLMKube/commit/2c9000cf6e1a55ad4b1e98dde4fb11ba5840f84f))
* **runtime:** Blackwell-ready image pins, NVIDIA llama.cpp divert, runtimeImages overrides, platform floors ([#1197](https://github.com/defilantech/LLMKube/issues/1197)) ([#1204](https://github.com/defilantech/LLMKube/issues/1204)) ([9d40b36](https://github.com/defilantech/LLMKube/commit/9d40b369dd093f8135165e0292ca0c97ab6f16a2))
* **webhook:** admission-time gpuSharing validation ([#1196](https://github.com/defilantech/LLMKube/issues/1196) story 5) ([#1206](https://github.com/defilantech/LLMKube/issues/1206)) ([a9de8f7](https://github.com/defilantech/LLMKube/commit/a9de8f7a9d0d57d7588ae96a830275cbe431e482))


### Bug Fixes

* **agent:** inject current date into issue-fix prompt and anchor research queries ([#1202](https://github.com/defilantech/LLMKube/issues/1202)) ([#1207](https://github.com/defilantech/LLMKube/issues/1207)) ([5067095](https://github.com/defilantech/LLMKube/commit/506709596bd2d50c72c3948a33b054cd4de9398e))
* **chart:** nil-safe gpuSharing navigation in deployment args ([#1209](https://github.com/defilantech/LLMKube/issues/1209)) ([bbbcdcf](https://github.com/defilantech/LLMKube/commit/bbbcdcfc43dc859d59f25e4d389a052becf44349))
* **codegen:** regenerate stale committed codegen and widen the sync check ([#1190](https://github.com/defilantech/LLMKube/issues/1190)) ([aedcb80](https://github.com/defilantech/LLMKube/commit/aedcb800a65125ea9e93e86c39919316a69991bd))
* **deps:** bump golang.org/x/text to v0.39.0 (GO-2026-5970) ([#1192](https://github.com/defilantech/LLMKube/issues/1192)) ([af5c78e](https://github.com/defilantech/LLMKube/commit/af5c78ebd8d8ba0fe565182aaaaba6ae08225e39))
* **foreman:** bound reasoning-model coder turns with a per-turn token budget ([#1175](https://github.com/defilantech/LLMKube/issues/1175)) ([5100c11](https://github.com/defilantech/LLMKube/commit/5100c112873211b880bc208897864ba8d42fdcec))
* **foreman:** count identical read_file re-reads as no-progress under the edit-free nudge ([#1179](https://github.com/defilantech/LLMKube/issues/1179)) ([2fad7ec](https://github.com/defilantech/LLMKube/commit/2fad7ecb7edb12d2ed23a588377908cd53af7790))
* **foreman:** inject Workload.spec.intent into coder prompts ([#1201](https://github.com/defilantech/LLMKube/issues/1201)) ([#1203](https://github.com/defilantech/LLMKube/issues/1203)) ([9a8371c](https://github.com/defilantech/LLMKube/commit/9a8371c41d8fd72de9a77768c1b84c5d7d213de9))
* **foreman:** warn when an MCP allowlist entry matches no server tool ([#1184](https://github.com/defilantech/LLMKube/issues/1184)) ([0664814](https://github.com/defilantech/LLMKube/commit/0664814236b24448b74802cb7935ae0298100f86))
* **foreman:** widen coder scope-overlap gate to a bottom-quartile floor ([#1181](https://github.com/defilantech/LLMKube/issues/1181)) ([f07cba4](https://github.com/defilantech/LLMKube/commit/f07cba4c9aed5761a5c3a810437d1688744db241))
* **webhook:** serve GPUQuota webhook at its configured path, with e2e coverage ([#416](https://github.com/defilantech/LLMKube/issues/416)) ([#1195](https://github.com/defilantech/LLMKube/issues/1195)) ([b377f52](https://github.com/defilantech/LLMKube/commit/b377f52e88aa919ca379e3b29d7e34bc1ef22725))


### Documentation

* **grafana:** AMD (Strix/gfx1151) GPU observability dashboard ([#1188](https://github.com/defilantech/LLMKube/issues/1188)) ([3da1f2b](https://github.com/defilantech/LLMKube/commit/3da1f2b45ebea4ff04c69efc1b721a1c4bf5ed70))
* **observability:** multi-tenancy guide + GPUQuota Grafana dashboard ([#1097](https://github.com/defilantech/LLMKube/issues/1097)) ([#1194](https://github.com/defilantech/LLMKube/issues/1194)) ([aedbd52](https://github.com/defilantech/LLMKube/commit/aedbd52e1c3f082c7dc8ec3dc8b0786cacccdcbf))
* **operations:** GPU sharing guide ([#1196](https://github.com/defilantech/LLMKube/issues/1196) story 6) ([#1208](https://github.com/defilantech/LLMKube/issues/1208)) ([c9007a3](https://github.com/defilantech/LLMKube/commit/c9007a3b15540478c55aef040b69917ea7560bb6))

## [0.9.8](https://github.com/defilantech/LLMKube/compare/v0.9.7...v0.9.8) (2026-07-19)


### Features

* **controller:** add InferenceService hardware-labels info metric ([#1121](https://github.com/defilantech/LLMKube/issues/1121)) ([#1160](https://github.com/defilantech/LLMKube/issues/1160)) ([039adaa](https://github.com/defilantech/LLMKube/commit/039adaa926b76eb31bc36a512ea82e1ee70dd511))
* **controller:** add llamacpp-router runtime for multi-model serving ([#1152](https://github.com/defilantech/LLMKube/issues/1152)) ([fae5983](https://github.com/defilantech/LLMKube/commit/fae5983242226dd70eb1345c221b1188072b6d27))
* **controller:** explicit vllm serve entrypoint for image-agnostic vLLM ([#1164](https://github.com/defilantech/LLMKube/issues/1164)) ([#1165](https://github.com/defilantech/LLMKube/issues/1165)) ([3eeb580](https://github.com/defilantech/LLMKube/commit/3eeb580f31d6ac47c265b447638fdfbd2f92b0c3))
* **controller:** pass staged model directory to vLLM/SGLang for multi-file models ([#1157](https://github.com/defilantech/LLMKube/issues/1157)) ([#1159](https://github.com/defilantech/LLMKube/issues/1159)) ([a24fa94](https://github.com/defilantech/LLMKube/commit/a24fa948038561d3e5b80ec0da84038844688c37))
* **controller:** ROCm/HIP runtime tier for AMD nodes ([#701](https://github.com/defilantech/LLMKube/issues/701)) ([#1154](https://github.com/defilantech/LLMKube/issues/1154)) ([3704d47](https://github.com/defilantech/LLMKube/commit/3704d476fa650449598330ca4b91950bdc3c7ed0))
* **finalize:** gate foreman-finalize on the Foreman verify verdict ([#1150](https://github.com/defilantech/LLMKube/issues/1150)) ([#1153](https://github.com/defilantech/LLMKube/issues/1153)) ([5c7b2cd](https://github.com/defilantech/LLMKube/commit/5c7b2cde7476c24dee0507d082e3751236385588))
* **foreman:** in-executor envtest gate feedback loop ([#768](https://github.com/defilantech/LLMKube/issues/768)) ([#1135](https://github.com/defilantech/LLMKube/issues/1135)) ([074544a](https://github.com/defilantech/LLMKube/commit/074544a64ec35c9fe08ed8e5b003b22799947f19))
* **foreman:** provider-neutral CodeHost/WorkItems/ChangePolicy seams ([#1158](https://github.com/defilantech/LLMKube/issues/1158)) ([#1161](https://github.com/defilantech/LLMKube/issues/1161)) ([d3a8ad6](https://github.com/defilantech/LLMKube/commit/d3a8ad65b36375ef7808d8c3f0f52b72282efdfd))
* **observability:** per-InferenceService SLO declaration via Pyrra ([#415](https://github.com/defilantech/LLMKube/issues/415)) ([#1149](https://github.com/defilantech/LLMKube/issues/1149)) ([4ae022c](https://github.com/defilantech/LLMKube/commit/4ae022cc862ed0200ba4ea51727324a06fa51166))


### Bug Fixes

* bump boilerplate copyright year 2025 -&gt; 2026 ([#1162](https://github.com/defilantech/LLMKube/issues/1162)) ([#1163](https://github.com/defilantech/LLMKube/issues/1163)) ([30dfaf2](https://github.com/defilantech/LLMKube/commit/30dfaf22958b8cd2d9aa98a58af4a1bd0d24da09))


### Documentation

* document strict-taint model caches ([#1132](https://github.com/defilantech/LLMKube/issues/1132)) ([9250996](https://github.com/defilantech/LLMKube/commit/9250996c42f377dfd2915cfded6fbb219d3fe7ce))

## [0.9.7](https://github.com/defilantech/LLMKube/compare/v0.9.6...v0.9.7) (2026-07-16)


### Features

* **cli:** envtest-verify the slicer's integrated branch (Fixes [#1137](https://github.com/defilantech/LLMKube/issues/1137)) ([#1141](https://github.com/defilantech/LLMKube/issues/1141)) ([a7622c2](https://github.com/defilantech/LLMKube/commit/a7622c2a988fe8f1479d2411a21d27ffd7a18405))
* **foreman:** guide coders to verify volatile external facts via MCP research tools ([#1134](https://github.com/defilantech/LLMKube/issues/1134)) ([390c945](https://github.com/defilantech/LLMKube/commit/390c945cf5d64beb46863fe974ba4c8e039a99cd))
* **foreman:** opt-in coder escalation on capability-wall failures ([#1108](https://github.com/defilantech/LLMKube/issues/1108)) ([#1128](https://github.com/defilantech/LLMKube/issues/1128)) ([68e2211](https://github.com/defilantech/LLMKube/commit/68e221129cbd3e512614faeca5ca8f6ad9e496d1))
* **metal-agent:** expose oMLX paged SSD cache configuration ([#278](https://github.com/defilantech/LLMKube/issues/278)) ([#1129](https://github.com/defilantech/LLMKube/issues/1129)) ([095e4a2](https://github.com/defilantech/LLMKube/commit/095e4a21733a2873d2282645c6d1337fc7a9e00f))
* **router:** in-memory rolling-window budget accounting engine ([#434](https://github.com/defilantech/LLMKube/issues/434)) ([#1130](https://github.com/defilantech/LLMKube/issues/1130)) ([c6ba850](https://github.com/defilantech/LLMKube/commit/c6ba8504a6135ea457290803c85416994356e0de))
* **scripts:** add foreman-finalize.sh post-GO branch finalizer ([#1126](https://github.com/defilantech/LLMKube/issues/1126)) ([8d17e25](https://github.com/defilantech/LLMKube/commit/8d17e251f9babb9534e273e34303a5edf6d1c8a7))
* Support pinned multi-file Hugging Face models ([#1110](https://github.com/defilantech/LLMKube/issues/1110)) ([#1138](https://github.com/defilantech/LLMKube/issues/1138)) ([e2d3441](https://github.com/defilantech/LLMKube/commit/e2d34410950d1ec91819bb7049d811f56852a1de))


### Bug Fixes

* **foreman:** abort orphaned agent loop when its AgenticTask is deleted (Fixes [#1136](https://github.com/defilantech/LLMKube/issues/1136)) ([#1140](https://github.com/defilantech/LLMKube/issues/1140)) ([471a00c](https://github.com/defilantech/LLMKube/commit/471a00c4811405fc251b9bd69a927d3e1c817637))
* **scripts:** foreman-finalize handles Foreman CRDs, clean-tree, and title override ([#1131](https://github.com/defilantech/LLMKube/issues/1131)) ([db3eeaf](https://github.com/defilantech/LLMKube/commit/db3eeafb3b5933591f7a796a99a41bb020cce77a))

## [0.9.6](https://github.com/defilantech/LLMKube/compare/v0.9.5...v0.9.6) (2026-07-14)


### Features

* **api:** add GPUQuota CRD types for multi-tenant GPU governance ([#1101](https://github.com/defilantech/LLMKube/issues/1101)) ([5dd867a](https://github.com/defilantech/LLMKube/commit/5dd867a5118dccdbb38a14e44a159d7cbcaf8727))
* **controller:** add GPUQuota status reconciler ([#1117](https://github.com/defilantech/LLMKube/issues/1117)) ([1d583e4](https://github.com/defilantech/LLMKube/commit/1d583e4cd611b5a5b19d2a73e254267c3f6464e1))
* **controller:** add GPUQuota validating webhook for InferenceService ([#1118](https://github.com/defilantech/LLMKube/issues/1118)) ([26804bd](https://github.com/defilantech/LLMKube/commit/26804bd8debe7c5884b50dcb5a2fafef69975926))
* **controller:** add s3:// model source via curl --aws-sigv4 ([#1098](https://github.com/defilantech/LLMKube/issues/1098)) ([#1125](https://github.com/defilantech/LLMKube/issues/1125)) ([ed35142](https://github.com/defilantech/LLMKube/commit/ed3514269a668328c571e8e7d6583251ed58f81d))
* **foreman:** preserve a coder's gate-failed branch instead of discarding it ([#1115](https://github.com/defilantech/LLMKube/issues/1115)) ([bc39c77](https://github.com/defilantech/LLMKube/commit/bc39c77fec4707b553d4925ebe7e7ea0304f680e))
* **helm:** gate InferenceService quota webhook and tenant RBAC behind multitenancy toggle ([#1122](https://github.com/defilantech/LLMKube/issues/1122)) ([26a994e](https://github.com/defilantech/LLMKube/commit/26a994ef54f71d84614abd9db8b789f0b57e4d2f))
* **quota:** add GPUQuota admission decision function ([#1107](https://github.com/defilantech/LLMKube/issues/1107)) ([4897093](https://github.com/defilantech/LLMKube/commit/4897093b557b589e0382c40832f0070eb00e2ef5))
* **runtime:** close out the SGLang kitchen-sink ([#1060](https://github.com/defilantech/LLMKube/issues/1060)): minor flags, accept thresholds, typed LoRA adapters, LoRAAdapter CRD ([#1103](https://github.com/defilantech/LLMKube/issues/1103)) ([8edf8bd](https://github.com/defilantech/LLMKube/commit/8edf8bdbcb49d7541c187bc750f673dc05581b12))


### Bug Fixes

* **foreman:** honor GateProfile source extensions in scope-overlap issue-ref extraction ([#1120](https://github.com/defilantech/LLMKube/issues/1120)) ([0c20431](https://github.com/defilantech/LLMKube/commit/0c20431fe280c56d542c17cf101fa5a168d1145d))


### Documentation

* **samples:** add air-gapped local file-path model source example ([#1099](https://github.com/defilantech/LLMKube/issues/1099)) ([#1124](https://github.com/defilantech/LLMKube/issues/1124)) ([913ff3d](https://github.com/defilantech/LLMKube/commit/913ff3d05b8e52266952d727361adaddd8ff501b))

## [0.9.5](https://github.com/defilantech/LLMKube/compare/v0.9.4...v0.9.5) (2026-07-13)


### Features

* **ci:** validate config/samples against CRD schemas (Fixes [#1021](https://github.com/defilantech/LLMKube/issues/1021)) ([#1083](https://github.com/defilantech/LLMKube/issues/1083)) ([b3ae847](https://github.com/defilantech/LLMKube/commit/b3ae84711c8447e6e33c02ef3c55d9c1dc7d3741))
* **cli:** add --planner-token for gateway-routed planner (Fixes [#1053](https://github.com/defilantech/LLMKube/issues/1053)) ([#1090](https://github.com/defilantech/LLMKube/issues/1090)) ([f71d2cc](https://github.com/defilantech/LLMKube/commit/f71d2cc425aefa093c08acd696896ba9ad6a7170))
* **controller:** add extraVolumes/extraVolumeMounts passthrough on InferenceService ([#1079](https://github.com/defilantech/LLMKube/issues/1079)) ([80e004c](https://github.com/defilantech/LLMKube/commit/80e004c3716c58f900ac9c43d2b5cd94ba25d896))
* **controller:** extend drain-before-roll idle checks to vLLM, TGI, SGLang, and multi-replica services ([#1088](https://github.com/defilantech/LLMKube/issues/1088)) ([1d884df](https://github.com/defilantech/LLMKube/commit/1d884dfa13627d2064e970727b5ae78cc52f2f10))
* **foreman:** expose CRD status as Prometheus metrics via CRS (Fixes [#1001](https://github.com/defilantech/LLMKube/issues/1001)) ([#1086](https://github.com/defilantech/LLMKube/issues/1086)) ([a459748](https://github.com/defilantech/LLMKube/commit/a45974879ed135c49bb38e525c8281e40de53c55))
* **foreman:** honest-verdict slice 1 (claim evidence + work-class policy) ([#1078](https://github.com/defilantech/LLMKube/issues/1078)) ([6f2c216](https://github.com/defilantech/LLMKube/commit/6f2c2167747c546d72476691bf371b410690008c))


### Bug Fixes

* **ci:** honor x-kubernetes-preserve-unknown-fields in validate-samples (Fixes [#1085](https://github.com/defilantech/LLMKube/issues/1085)) ([#1091](https://github.com/defilantech/LLMKube/issues/1091)) ([5447e88](https://github.com/defilantech/LLMKube/commit/5447e883983640e6718c6a5bce355e8ea77dd1d4))
* **cli:** scope slicer branch names by run id (Fixes [#1054](https://github.com/defilantech/LLMKube/issues/1054)) ([#1081](https://github.com/defilantech/LLMKube/issues/1081)) ([9288401](https://github.com/defilantech/LLMKube/commit/92884013ebf1140ece46971c960fe27f378025b2))
* **controller:** default Model accelerator from gpu.runtime (Fixes [#1074](https://github.com/defilantech/LLMKube/issues/1074)) ([#1087](https://github.com/defilantech/LLMKube/issues/1087)) ([0390c0f](https://github.com/defilantech/LLMKube/commit/0390c0f2248b04ab316a7183ad9108936ba819d3))
* **slicer:** reject trailing-underscore pins at plan validation (Fixes [#1058](https://github.com/defilantech/LLMKube/issues/1058)) ([#1082](https://github.com/defilantech/LLMKube/issues/1082)) ([d4118d3](https://github.com/defilantech/LLMKube/commit/d4118d3e090d243fe49e7be9f373468d02a08de8))
* **slicer:** surface pinned-prefix drift (Fixes [#1084](https://github.com/defilantech/LLMKube/issues/1084)) ([#1089](https://github.com/defilantech/LLMKube/issues/1089)) ([0f6edd2](https://github.com/defilantech/LLMKube/commit/0f6edd23b9852f0abdb08105ac80f8fdb4ac711c))


### Documentation

* **proposals:** honest-verdict harness design (declare-then-verify coder gates) ([#1076](https://github.com/defilantech/LLMKube/issues/1076)) ([630de33](https://github.com/defilantech/LLMKube/commit/630de33b069c2c52a2824666a77aa9963d1f0696))

## [0.9.4](https://github.com/defilantech/LLMKube/compare/v0.9.3...v0.9.4) (2026-07-11)


### Features

* **chart:** support multiple agent fleets in one release ([#1028](https://github.com/defilantech/LLMKube/issues/1028)) ([a9a6c6b](https://github.com/defilantech/LLMKube/commit/a9a6c6bf2e40efddb16df80ac0ba4bdc7f7a71bb))
* **cli:** --revise-from-branch on foreman dispatch for in-place PR refresh ([#1043](https://github.com/defilantech/LLMKube/issues/1043)) ([26f807b](https://github.com/defilantech/LLMKube/commit/26f807bfe28652ae628ab9e5eca1a9ba33781ede))
* **cli:** llmkube foreman slice renders a sliced Workload from a plan ([#1049](https://github.com/defilantech/LLMKube/issues/1049)) ([ce586ed](https://github.com/defilantech/LLMKube/commit/ce586ed73b5b51a6509273c0b08adf183db195a3))
* **cli:** plan an issue into slices in llmkube foreman slice ([#1050](https://github.com/defilantech/LLMKube/issues/1050)) ([c4a967c](https://github.com/defilantech/LLMKube/commit/c4a967c89735836980ea04e4666d69c9f2ca89c7))
* **foreman:** flag unverifiable facts instead of inventing them (slicer anti-confabulation) ([#1062](https://github.com/defilantech/LLMKube/issues/1062)) ([81bbfe9](https://github.com/defilantech/LLMKube/commit/81bbfe9f03fd10018dfce4e2fa2944c779b17fbe))
* **foreman:** integrate + reconcile AgenticTask kinds + slice payload ([#1037](https://github.com/defilantech/LLMKube/issues/1037)) ([0899e9f](https://github.com/defilantech/LLMKube/commit/0899e9f9651747df5837d46b229bca6de80b9cc3))
* **foreman:** integrate library for disjoint slice union ([#1036](https://github.com/defilantech/LLMKube/issues/1036)) ([39131f6](https://github.com/defilantech/LLMKube/commit/39131f6d707b9190385175c89fa8d4f718a9726e))
* **foreman:** make the EditFreeStreak guard grounding-aware ([#1067](https://github.com/defilantech/LLMKube/issues/1067)) ([63a71ae](https://github.com/defilantech/LLMKube/commit/63a71ae5e3278cf927f3f0e9c1c7e3781b77d36e))
* **foreman:** reconcile library for sliced-workload interface drift ([#1034](https://github.com/defilantech/LLMKube/issues/1034)) ([b14f687](https://github.com/defilantech/LLMKube/commit/b14f687b07c6afb88c9902f9a7812627cf8a4346))
* **foreman:** run_integrate tool for sliced-workload union ([#1045](https://github.com/defilantech/LLMKube/issues/1045)) ([5098b4e](https://github.com/defilantech/LLMKube/commit/5098b4ec86f11414f3e4de0df9040d0f0dd2853e))
* **foreman:** run_reconcile tool for sliced-workload drift check ([#1046](https://github.com/defilantech/LLMKube/issues/1046)) ([6bde143](https://github.com/defilantech/LLMKube/commit/6bde14346aee1acd53753688e9f8b016a5048874))
* **foreman:** ship default integrate/reconcile Agents for sliced workloads ([#1052](https://github.com/defilantech/LLMKube/issues/1052)) ([00dd7c0](https://github.com/defilantech/LLMKube/commit/00dd7c003a393698a467b2a19d0ea3f646b02684))
* **runtime:** add SGLang runtime backend ([#974](https://github.com/defilantech/LLMKube/issues/974)) ([#1059](https://github.com/defilantech/LLMKube/issues/1059)) ([9daa186](https://github.com/defilantech/LLMKube/commit/9daa186ae9ed6ff2b53c8f7d4c193daa19343047))


### Bug Fixes

* **cli:** keep the slicer planner output to YAML only (fixes [#1062](https://github.com/defilantech/LLMKube/issues/1062) regression) ([#1064](https://github.com/defilantech/LLMKube/issues/1064)) ([5d0eb9c](https://github.com/defilantech/LLMKube/commit/5d0eb9c67e85450e40c73095d52408f50091f9cd))
* **foreman:** add payload.branchStrategy to stop stale revisions reverting merged work ([#1042](https://github.com/defilantech/LLMKube/issues/1042)) ([9f806d4](https://github.com/defilantech/LLMKube/commit/9f806d476befe91d10afda0d682115720d6abc55))
* **foreman:** anchor recovery soft-reset at merge-base branch point ([#1044](https://github.com/defilantech/LLMKube/issues/1044)) ([2492d15](https://github.com/defilantech/LLMKube/commit/2492d15b1b7f8245f043bf22dbd62c52f3b5ad53))
* **foreman:** default to rebase when reviseFromBranch is set without branchStrategy ([#1065](https://github.com/defilantech/LLMKube/issues/1065)) ([2792634](https://github.com/defilantech/LLMKube/commit/27926347e67f4042f0b73f6f7452ac4318ce0c1d))
* **foreman:** set fsGroup on the gate pod so non-root gates can write XDG_DATA_HOME ([#1068](https://github.com/defilantech/LLMKube/issues/1068)) ([7465e2b](https://github.com/defilantech/LLMKube/commit/7465e2bbb0764ad3ff2d5f12a7cce3db3202ea32))
* **foreman:** stop the coder from running envtest it cannot run ([#1070](https://github.com/defilantech/LLMKube/issues/1070)) ([bf203fe](https://github.com/defilantech/LLMKube/commit/bf203fe04ba3452b5ffc167cbab3b4578a09c5d6))
* **release:** publish a cross-platform Homebrew formula, not a macOS-only cask ([#1041](https://github.com/defilantech/LLMKube/issues/1041)) ([32dcfea](https://github.com/defilantech/LLMKube/commit/32dcfea7d90c73d1cf333bafe61a1bac0abd6fcf))
* **slicer:** give the union commit an explicit git identity ([#1057](https://github.com/defilantech/LLMKube/issues/1057)) ([15d906f](https://github.com/defilantech/LLMKube/commit/15d906fe58b6edeb69837833ab7927add3ae69cd))

## [0.9.3](https://github.com/defilantech/LLMKube/compare/v0.9.2...v0.9.3) (2026-07-09)


### Bug Fixes

* **controller:** drop invalid --enable-metrics flag from vLLM runtime ([#1031](https://github.com/defilantech/LLMKube/issues/1031)) ([9b9450d](https://github.com/defilantech/LLMKube/commit/9b9450dd2cdaf1df5874209778f11eaf2ba89bbc))

## [0.9.2](https://github.com/defilantech/LLMKube/compare/v0.9.1...v0.9.2) (2026-07-09)


### Features

* **foreman:** coder grounding rail (flag doc-contradicting metric writes) ([#1017](https://github.com/defilantech/LLMKube/issues/1017)) ([aa969ed](https://github.com/defilantech/LLMKube/commit/aa969ed6c490ef075aeb4ec0f5cabdd71c384c7e))
* **foreman:** distinct ALREADY-RESOLVED coder outcome ([#970](https://github.com/defilantech/LLMKube/issues/970)) ([#1011](https://github.com/defilantech/LLMKube/issues/1011)) ([8e041e0](https://github.com/defilantech/LLMKube/commit/8e041e0d56b2b0f0649d87954f97c6ebeb7a8198))
* **foreman:** flag a GO that changes no functional production code ([#1024](https://github.com/defilantech/LLMKube/issues/1024)) ([3e1a6fb](https://github.com/defilantech/LLMKube/commit/3e1a6fb32bcdb7156eec17ea5fdf07823b40108e))
* **foreman:** MCP client for agents (Phase 1: HTTP transport, context7) ([#1014](https://github.com/defilantech/LLMKube/issues/1014)) ([d34343f](https://github.com/defilantech/LLMKube/commit/d34343fb8a53cec4bf7caa41380fcf2dfd253835))
* **foreman:** semantic issueAsk verification instead of verbatim substring ([#1020](https://github.com/defilantech/LLMKube/issues/1020)) ([85d92ee](https://github.com/defilantech/LLMKube/commit/85d92eebaab65aa902675ef2d70f1d97283901c6))
* **foreman:** str_replace escalates to write_file after repeated failures ([#1026](https://github.com/defilantech/LLMKube/issues/1026)) ([de1b8cb](https://github.com/defilantech/LLMKube/commit/de1b8cbc89d1a9da6de123156b7563b2a5ae513b))


### Bug Fixes

* **foreman:** exempt REJECT from grounded-finding demotion ([#1008](https://github.com/defilantech/LLMKube/issues/1008)) ([18098cb](https://github.com/defilantech/LLMKube/commit/18098cb3b98d4a947da8ffc76b03ac706fa8d832))
* **foreman:** gate Job downloads the go.mod toolchain (GOTOOLCHAIN=auto) ([#1019](https://github.com/defilantech/LLMKube/issues/1019)) ([5f4c51c](https://github.com/defilantech/LLMKube/commit/5f4c51cf04d1755dcf666c35ae35d03fe5b57f53))
* **foreman:** guard file-less findings + resolve bare/absolute paths in grounding rail ([#1009](https://github.com/defilantech/LLMKube/issues/1009)) ([304a2b8](https://github.com/defilantech/LLMKube/commit/304a2b851e7ae1135ecc9ca5dc2ff1627696917f))
* **foreman:** reap audit ConfigMaps older than retention ([#990](https://github.com/defilantech/LLMKube/issues/990)) ([#1027](https://github.com/defilantech/LLMKube/issues/1027)) ([08d06d6](https://github.com/defilantech/LLMKube/commit/08d06d6bd3595af114cc21ae9c492202c1184893))
* **foreman:** reviewer diffs against the upstream base, not stale local fork main ([#1006](https://github.com/defilantech/LLMKube/issues/1006)) ([6ef7278](https://github.com/defilantech/LLMKube/commit/6ef72781ad1f74e4f703a53b57df46dde5ee9d09))
* **metrics:** remove dead metrics + phantom PrometheusRule error-rate rule ([#1010](https://github.com/defilantech/LLMKube/issues/1010)) ([7c92f3f](https://github.com/defilantech/LLMKube/commit/7c92f3fa6d1b6f9a7b9f1ea8a9e13efe9d77262a))

## [0.9.1](https://github.com/defilantech/LLMKube/compare/v0.9.0...v0.9.1) (2026-07-07)


### Features

* **chart:** gate CRD installation behind crds.enabled toggle ([#998](https://github.com/defilantech/LLMKube/issues/998)) ([acf2e6a](https://github.com/defilantech/LLMKube/commit/acf2e6a23de8072ddd62ff129be7300ec8c12bf1))
* **foreman:** append actionable steers to structural-lint gate feedback ([#984](https://github.com/defilantech/LLMKube/issues/984)) ([4d496c6](https://github.com/defilantech/LLMKube/commit/4d496c6b0a01365ecfbbe6a80ad6ff392fe91f61))
* **foreman:** closest-line fallback when str_replace has no unique anchor ([#1000](https://github.com/defilantech/LLMKube/issues/1000)) ([02ec677](https://github.com/defilantech/LLMKube/commit/02ec6776634ee6732b2c238f0921d691c67e1264))
* **foreman:** grounded-finding rail for reviewer NO-GO verdicts ([#988](https://github.com/defilantech/LLMKube/issues/988)) ([cadbd30](https://github.com/defilantech/LLMKube/commit/cadbd3035253886accb37a5ded49291be5bda512))
* **foreman:** verdict-from-findings rail (promote GO with a grounded blocker) ([#992](https://github.com/defilantech/LLMKube/issues/992)) ([b82fcca](https://github.com/defilantech/LLMKube/commit/b82fccab3f8408583df6c70ec4a625b1d1f6bfa7))


### Bug Fixes

* **cachekey:** unify model cache-key derivation across controller and CLI ([#985](https://github.com/defilantech/LLMKube/issues/985)) ([1fb122c](https://github.com/defilantech/LLMKube/commit/1fb122c77a88b3acce1e335645354f618ef2ae24))
* **foreman:** grant coder Job pods get on secrets for cloud-proxy auth ([#987](https://github.com/defilantech/LLMKube/issues/987)) ([ffe45d7](https://github.com/defilantech/LLMKube/commit/ffe45d7e661d4a02a3525a8b20564eff0b472fb3))
* **foreman:** key test-presence gate on net-new functions only ([#983](https://github.com/defilantech/LLMKube/issues/983)) ([0236630](https://github.com/defilantech/LLMKube/commit/0236630ec16cbb9ef6108adfc443e405834ea348))
* **foreman:** tolerate self-committed model work and detect git apply edits ([#995](https://github.com/defilantech/LLMKube/issues/995)) ([730d1cd](https://github.com/defilantech/LLMKube/commit/730d1cd17c4d2fa4c9ec39e3eeaf86fecafb9b3c))
* **foreman:** truncate over-length submit_result summaries instead of rejecting ([#999](https://github.com/defilantech/LLMKube/issues/999)) ([8c36edd](https://github.com/defilantech/LLMKube/commit/8c36edd734ed200bbee6bb89f7fe7c03ff56e527))


### Documentation

* **cachekey:** note the metal literal mirrors acceleratorMetal ([#993](https://github.com/defilantech/LLMKube/issues/993)) ([ae9e20d](https://github.com/defilantech/LLMKube/commit/ae9e20d800b5a6ad486d7e2cce5fc4dc40178c91))

## [0.9.0](https://github.com/defilantech/LLMKube/compare/v0.8.28...v0.9.0) (2026-07-05)


### ⚠ BREAKING CHANGES

* **security:** gate local/hostPath model sources + block controller SSRF (GHSA-jw3m-8q7m-f35r) ([#981](https://github.com/defilantech/LLMKube/issues/981))

### Features

* **foreman:** use the reviewer's summary as the opened-PR body ([#975](https://github.com/defilantech/LLMKube/issues/975)) ([e031ff5](https://github.com/defilantech/LLMKube/commit/e031ff56c892f1cde0908f7939ba9818278abcfd))


### Bug Fixes

* **foreman:** populate FleetNode.Status.CurrentTask so the scheduler spreads work ([#978](https://github.com/defilantech/LLMKube/issues/978)) ([d731a90](https://github.com/defilantech/LLMKube/commit/d731a9020c5f01cc7a03d2ff562549731c8a08d9))
* **foreman:** reap orphaned Draining FleetNodes so they stop leaking ([#980](https://github.com/defilantech/LLMKube/issues/980)) ([241ac4a](https://github.com/defilantech/LLMKube/commit/241ac4a036a9338203691f6789eeddb0cab1171b))
* **runtime:** bind inference servers to :: for IPv6-only clusters ([#973](https://github.com/defilantech/LLMKube/issues/973)) ([398d5c1](https://github.com/defilantech/LLMKube/commit/398d5c1582266cae66f50e5bbd4e5df84023e361))
* **security:** gate local/hostPath model sources + block controller SSRF (GHSA-jw3m-8q7m-f35r) ([#981](https://github.com/defilantech/LLMKube/issues/981)) ([ec2647f](https://github.com/defilantech/LLMKube/commit/ec2647fd4557962a971a1bc9435790b8e77ce961))

## [0.8.28](https://github.com/defilantech/LLMKube/compare/v0.8.27...v0.8.28) (2026-07-04)


### Features

* **foreman:** bounded fix iteration on reviewer NO-GO instead of terminal failure ([#959](https://github.com/defilantech/LLMKube/issues/959)) ([d820fff](https://github.com/defilantech/LLMKube/commit/d820fffa8839a591d448f5368bee9f1c9e3d58a2))
* **foreman:** coder-tier escalation, re-dispatch a failed coder to a larger model ([#964](https://github.com/defilantech/LLMKube/issues/964)) ([ce8f655](https://github.com/defilantech/LLMKube/commit/ce8f6555115602c3bcc7b116a6bf63471ec3638d))
* **foreman:** executor-owned revise-from-branch restore for revision tasks ([#967](https://github.com/defilantech/LLMKube/issues/967)) ([b76051c](https://github.com/defilantech/LLMKube/commit/b76051c77ab352a7d2585af87b0fa53cc5a11522))
* **foreman:** open the pull request on review GO ([#956](https://github.com/defilantech/LLMKube/issues/956)) ([fd852e1](https://github.com/defilantech/LLMKube/commit/fd852e1957874fda837e5d96dc4b2c28f4116d38))
* **inference:** add spec.modelCache.claimName for user-owned cache PVCs ([#960](https://github.com/defilantech/LLMKube/issues/960)) ([aab5a58](https://github.com/defilantech/LLMKube/commit/aab5a58bf70b4752ab94a53d0f5175e877327172))


### Bug Fixes

* **foreman:** accept workspace-internal absolute paths in resolveInside ([#957](https://github.com/defilantech/LLMKube/issues/957)) ([34b126c](https://github.com/defilantech/LLMKube/commit/34b126c27465471bac0b89c9f9f32824e56aa0c4))
* **foreman:** defer generic self-gate when runtime is missing from coder image ([#958](https://github.com/defilantech/LLMKube/issues/958)) ([df185ec](https://github.com/defilantech/LLMKube/commit/df185ec9d3538c9e524fbc54d5fbef2ecbaaf2e9))
* **foreman:** reject no-op str_replace where old_string equals new_string ([#969](https://github.com/defilantech/LLMKube/issues/969)) ([c71f38b](https://github.com/defilantech/LLMKube/commit/c71f38b2d0818e26311dbfed39204195adbcd60d))
* **foreman:** scope-overlap check catches Go files in new directories ([#962](https://github.com/defilantech/LLMKube/issues/962)) ([486a944](https://github.com/defilantech/LLMKube/commit/486a944cb4630a8da1fe6126ed267469ab271bbf))
* **inference:** warn when modelCache.claimName is silently ignored ([#966](https://github.com/defilantech/LLMKube/issues/966)) ([d49cd22](https://github.com/defilantech/LLMKube/commit/d49cd2202a74d92de3d188c7439b1d69d69362ad))


### Documentation

* register the Karpenter GPU autoscaling guide in nav.yaml ([#954](https://github.com/defilantech/LLMKube/issues/954)) ([88b9c7d](https://github.com/defilantech/LLMKube/commit/88b9c7d17d1565193cd8c4be9d1f85482b070aa5))

## [0.8.27](https://github.com/defilantech/LLMKube/compare/v0.8.26...v0.8.27) (2026-07-02)


### Features

* **foreman:** str_replace fuzzy recovery for old_string drift + write_file steering ([#943](https://github.com/defilantech/LLMKube/issues/943)) ([bab4631](https://github.com/defilantech/LLMKube/commit/bab463120c56a4067ebf0fa17eecfa9e96a5902a))


### Bug Fixes

* **foreman:** agent claims tasks depth-first so verify/review don't starve ([#947](https://github.com/defilantech/LLMKube/issues/947)) ([323423d](https://github.com/defilantech/LLMKube/commit/323423d51f5d53d5988c7e50e746c4582b06b630))
* **foreman:** chart exposes --foreman-namespace so gate Jobs land with the cache PVC ([#939](https://github.com/defilantech/LLMKube/issues/939)) ([0a9ff11](https://github.com/defilantech/LLMKube/commit/0a9ff11bd870099d5ed12e38e3adcb2176ea9635))
* **foreman:** do not resynthesize children on a terminating Workload ([#950](https://github.com/defilantech/LLMKube/issues/950)) ([f90cc49](https://github.com/defilantech/LLMKube/commit/f90cc49c55961c90d1aaaa7e1e1b375258bec07d))
* **foreman:** replace stale agent-owned branches on push rejection (force-with-lease) ([#948](https://github.com/defilantech/LLMKube/issues/948)) ([c55c6ce](https://github.com/defilantech/LLMKube/commit/c55c6cea3b962a610490565ac9ab010e61761548))
* **foreman:** substitute placeholder for empty assistant replies to avoid poisoning history ([#940](https://github.com/defilantech/LLMKube/issues/940)) ([6eb67f3](https://github.com/defilantech/LLMKube/commit/6eb67f38cc1486fbe3034006f34bde4a8c9d6993))


### Documentation

* metrics-driven autoscaling tutorial for InferenceService (HPA, custom metrics, node autoscaling) ([#952](https://github.com/defilantech/LLMKube/issues/952)) ([ebd5996](https://github.com/defilantech/LLMKube/commit/ebd5996eada69d7f4569be74f7660989693de925))

## [0.8.26](https://github.com/defilantech/LLMKube/compare/v0.8.25...v0.8.26) (2026-07-02)


### Features

* **foreman:** two-tier gate-check suite for the coder gate ([#931](https://github.com/defilantech/LLMKube/issues/931)) ([f7f469e](https://github.com/defilantech/LLMKube/commit/f7f469e60b9e46466e8125936cdea39257344147))

## [0.8.25](https://github.com/defilantech/LLMKube/compare/v0.8.24...v0.8.25) (2026-07-01)


### Features

* **foreman:** coder clones/pushes each task's own repo when no static remote ([#924](https://github.com/defilantech/LLMKube/issues/924)) ([88c334d](https://github.com/defilantech/LLMKube/commit/88c334df23d694b3db0779f94ef04ba2b203992a))

## [0.8.24](https://github.com/defilantech/LLMKube/compare/v0.8.23...v0.8.24) (2026-07-01)


### Bug Fixes

* preserve init-container SecurityContext in podTemplatesDiffer ([#922](https://github.com/defilantech/LLMKube/issues/922)) ([#923](https://github.com/defilantech/LLMKube/issues/923)) ([859841e](https://github.com/defilantech/LLMKube/commit/859841e7026c7c65ef850af89a3639851c2ca98b))


### Documentation

* add Jory Irving as Foreman area maintainer ([#926](https://github.com/defilantech/LLMKube/issues/926)) ([7513176](https://github.com/defilantech/LLMKube/commit/751317688dae26eb01b6931d648c23bb05169fe5))

## [0.8.23](https://github.com/defilantech/LLMKube/compare/v0.8.22...v0.8.23) (2026-07-01)


### Features

* **controller:** defer rollouts until idle ([#913](https://github.com/defilantech/LLMKube/issues/913)) ([aa404ff](https://github.com/defilantech/LLMKube/commit/aa404ff0dd49e376bd4c50bffbc553a39db33791))
* expose oMLX TurboQuant KV cache quantization settings ([#905](https://github.com/defilantech/LLMKube/issues/905)) ([68e0291](https://github.com/defilantech/LLMKube/commit/68e02916ab594625c33daa008b1d1b025362594c))
* **foreman:** controller/metal-agent runtime-arg parity guard ([#918](https://github.com/defilantech/LLMKube/issues/918)) ([92d3c1b](https://github.com/defilantech/LLMKube/commit/92d3c1ba649ff3d11d3ab009cef6fe1788e3a363))
* **foreman:** propagate gateProfile from Workload to decomposed tasks ([#920](https://github.com/defilantech/LLMKube/issues/920)) ([270b2fa](https://github.com/defilantech/LLMKube/commit/270b2facc0bfdb706fba7be5daebc55a9f29ae2f))
* **foreman:** reference-grounding check in the coder gate ([#906](https://github.com/defilantech/LLMKube/issues/906)) ([6296496](https://github.com/defilantech/LLMKube/commit/62964966b514c1bed0705f74086dc56d4089edba))


### Bug Fixes

* cache hf:// multi-file models instead of emptyDir ([#912](https://github.com/defilantech/LLMKube/issues/912)) ([8e69d74](https://github.com/defilantech/LLMKube/commit/8e69d74a63d0f3ebb3dec3c4c95214130f9b2580))
* **foreman:** recover str_replace from near-miss old_string ([#917](https://github.com/defilantech/LLMKube/issues/917)) ([4ce29e8](https://github.com/defilantech/LLMKube/commit/4ce29e85f8c3945d17acb50e3b140225b0fe3863))
* grant events.k8s.io to the operator event recorder ([#914](https://github.com/defilantech/LLMKube/issues/914)) ([5b23c4b](https://github.com/defilantech/LLMKube/commit/5b23c4bc2b1ce77271f42456e2c90afb78d2b655))

## [0.8.22](https://github.com/defilantech/LLMKube/compare/v0.8.21...v0.8.22) (2026-06-29)


### Features

* **foreman:** coder gate mutation checks (test-presence + neuter-survival) ([#899](https://github.com/defilantech/LLMKube/issues/899)) ([b235932](https://github.com/defilantech/LLMKube/commit/b235932461106ac887d77223e48f79163db15f15))


### Bug Fixes

* **foreman:** don't force-terminate a coder mid-verification after it has edited ([#896](https://github.com/defilantech/LLMKube/issues/896)) ([#898](https://github.com/defilantech/LLMKube/issues/898)) ([b097c29](https://github.com/defilantech/LLMKube/commit/b097c29963ec1c1588ac53b0ca7e4ce477630566))
* **foreman:** stamp real AgenticTask name on the post-push gate Job (not 'unknown') ([#894](https://github.com/defilantech/LLMKube/issues/894)) ([f8096d4](https://github.com/defilantech/LLMKube/commit/f8096d465ee030b3685cefc9563bdf5e04bb10ac))
* **metal-agent:** reap orphaned legacy Endpoints so mirror slices stop blackholing traffic ([#895](https://github.com/defilantech/LLMKube/issues/895)) ([6274fc5](https://github.com/defilantech/LLMKube/commit/6274fc5135c44eb635f0cd6289a3fd10dcdb1d2d))

## [0.8.21](https://github.com/defilantech/LLMKube/compare/v0.8.20...v0.8.21) (2026-06-28)


### Bug Fixes

* **controller:** run model-cache-prep init as root again (0.8.20 regression) ([#888](https://github.com/defilantech/LLMKube/issues/888)) ([8e98e50](https://github.com/defilantech/LLMKube/commit/8e98e500960bdbdf005b61e21ca2396132f1e141))


### Documentation

* **strix:** document amdgpu.lockup_timeout for device-lost resets ([#886](https://github.com/defilantech/LLMKube/issues/886)) ([4468d62](https://github.com/defilantech/LLMKube/commit/4468d6286f6d31d85337041d58e074f2ff66e7e9))

## [0.8.20](https://github.com/defilantech/LLMKube/compare/v0.8.19...v0.8.20) (2026-06-28)


### Features

* add spec.mode to auto-serve embedding and rerank models ([#866](https://github.com/defilantech/LLMKube/issues/866)) ([a7fa09f](https://github.com/defilantech/LLMKube/commit/a7fa09f295039ae7d3328f9155e745935931e9af))
* **cli:** add `llmkube foreman dispatch` to fan issues across coder agents ([#879](https://github.com/defilantech/LLMKube/issues/879)) ([1530754](https://github.com/defilantech/LLMKube/commit/1530754dbff1a1e6e47a187bbbcd71515d2ce4ef))
* **controller:** run model-cache-prep init non-root + document PSA/multi-tenancy caveats ([#883](https://github.com/defilantech/LLMKube/issues/883)) ([a8049f1](https://github.com/defilantech/LLMKube/commit/a8049f1c5de258efb54c32167114cae1143ef34a))
* **foreman:** add a goreleaser-config check to the coder gate ([#882](https://github.com/defilantech/LLMKube/issues/882)) ([c8535a7](https://github.com/defilantech/LLMKube/commit/c8535a7c14a3d50eb9e1bbd3d7da464bd8424767))
* **foreman:** add vulkan to the accelerator routing enum ([#878](https://github.com/defilantech/LLMKube/issues/878)) ([315dadc](https://github.com/defilantech/LLMKube/commit/315dadc53286c88f50bd50a4a2093403899488d5))
* **foreman:** branch the coder off upstream/main, not the stale fork base ([#875](https://github.com/defilantech/LLMKube/issues/875)) ([f4c382c](https://github.com/defilantech/LLMKube/commit/f4c382c168dc9acb989f5d9518492cd9f73763a5))
* **foreman:** deterministically resolve codegen drift in the coder gate ([#874](https://github.com/defilantech/LLMKube/issues/874)) ([332f7eb](https://github.com/defilantech/LLMKube/commit/332f7eb6b14fa01156ff4226622e429e852309bb))
* **foreman:** durable FleetNode labels via --node-labels (survive pod restart) ([#885](https://github.com/defilantech/LLMKube/issues/885)) ([fdda5a8](https://github.com/defilantech/LLMKube/commit/fdda5a8f0b99fe1da528659ea54cfece091983d7))
* **foreman:** scope-overlap guard catches wrong-subsystem coder drift ([#876](https://github.com/defilantech/LLMKube/issues/876)) ([795bf23](https://github.com/defilantech/LLMKube/commit/795bf2380168d0351b3259205f6644b59a581bfe))


### Bug Fixes

* **foreman:** raise coder agent memory limit default to 8Gi ([#884](https://github.com/defilantech/LLMKube/issues/884)) ([8b3ee32](https://github.com/defilantech/LLMKube/commit/8b3ee321fb12597394782e1691989d84f05bd625))


### Documentation

* add AI-assisted contribution policy ([#872](https://github.com/defilantech/LLMKube/issues/872)) ([e65f2fa](https://github.com/defilantech/LLMKube/commit/e65f2fa90f88982390e83e905b123a9d7e114579))
* **foreman:** enable a coder-capable in-cluster agent (image in llmkube-runtimes) ([#877](https://github.com/defilantech/LLMKube/issues/877)) ([9bc3d2c](https://github.com/defilantech/LLMKube/commit/9bc3d2cd280f87449c62d672c70c745bb85d36a3))

## [0.8.19](https://github.com/defilantech/LLMKube/compare/v0.8.18...v0.8.19) (2026-06-27)


### Features

* **foreman:** detect changed envtest packages + gate-job delegation seam (part 1 of [#859](https://github.com/defilantech/LLMKube/issues/859)) ([#860](https://github.com/defilantech/LLMKube/issues/860)) ([c745127](https://github.com/defilantech/LLMKube/commit/c7451274e4c47ffb2c1c481ea7ba33f67ddc4a84))
* **foreman:** ModelProfile CRD for per-model harness tuning ([#862](https://github.com/defilantech/LLMKube/issues/862)) ([#863](https://github.com/defilantech/LLMKube/issues/863)) ([90ad28b](https://github.com/defilantech/LLMKube/commit/90ad28bca52fcb04128fdf6f44bef8bbc4698203))
* **foreman:** post-push envtest gate (closes the in-loop timing flaw) ([#859](https://github.com/defilantech/LLMKube/issues/859)) ([#864](https://github.com/defilantech/LLMKube/issues/864)) ([71da4e2](https://github.com/defilantech/LLMKube/commit/71da4e2ed383a064377be6252f3d8577418478b3))


### Bug Fixes

* **controller:** make model cache writable on fsGroupPolicy=None CSIs ([#855](https://github.com/defilantech/LLMKube/issues/855)) ([#858](https://github.com/defilantech/LLMKube/issues/858)) ([8e1a30d](https://github.com/defilantech/LLMKube/commit/8e1a30d1ab3a734c54ca2379ecaaaf431372bc76))

## [0.8.18](https://github.com/defilantech/LLMKube/compare/v0.8.17...v0.8.18) (2026-06-26)


### Features

* **model:** stage multi-file artifacts ([#853](https://github.com/defilantech/LLMKube/issues/853)) ([ca22b84](https://github.com/defilantech/LLMKube/commit/ca22b84f508219269d4c6ca3df32b254bf70163c))
* **router:** TTFT + budget-utilization metrics, backend.provider span attr, Grafana dashboard ([#852](https://github.com/defilantech/LLMKube/issues/852)) ([b82cde1](https://github.com/defilantech/LLMKube/commit/b82cde1408adb33843c15f4d6bff7996d91ffcb3))


### Bug Fixes

* **controller:** propagate backend displayName into router-proxy config ([#849](https://github.com/defilantech/LLMKube/issues/849)) ([9f3b360](https://github.com/defilantech/LLMKube/commit/9f3b360b167034c5a898d1a506674df8ad5bb430))


### Documentation

* **foreman:** fix overview link that 404s the site build ([#848](https://github.com/defilantech/LLMKube/issues/848)) ([2f9b82b](https://github.com/defilantech/LLMKube/commit/2f9b82b3f84ccc3564f201a1574bd9133b0c41b3))
* **foreman:** non-Go projects (language gates) page ([#845](https://github.com/defilantech/LLMKube/issues/845)) ([d48cf6d](https://github.com/defilantech/LLMKube/commit/d48cf6d8fe2e942e204eec6686b62a64c3da5bdc))

## [0.8.17](https://github.com/defilantech/LLMKube/compare/v0.8.16...v0.8.17) (2026-06-25)


### Features

* **cli:** explicit model-cache control flags on deploy/delete (Fixes [#722](https://github.com/defilantech/LLMKube/issues/722)) ([#830](https://github.com/defilantech/LLMKube/issues/830)) ([9fc4187](https://github.com/defilantech/LLMKube/commit/9fc41876649a15f03d3121cd6a7bda07458b53af))
* **foreman:** durable audit-log record + llmkube audit export ([#837](https://github.com/defilantech/LLMKube/issues/837)) ([#838](https://github.com/defilantech/LLMKube/issues/838)) ([57d2ad0](https://github.com/defilantech/LLMKube/commit/57d2ad08ce24cf690ce9fd9e99adce0bce8f145e))
* **foreman:** GateProfile API type + language presets + resolver (Addresses [#839](https://github.com/defilantech/LLMKube/issues/839)) ([#840](https://github.com/defilantech/LLMKube/issues/840)) ([165a375](https://github.com/defilantech/LLMKube/commit/165a375ec52a2e9a786e2d0eca67853f3be0e9a8))
* **foreman:** run the fast gate from the resolved GateProfile (Addresses [#839](https://github.com/defilantech/LLMKube/issues/839)) ([#841](https://github.com/defilantech/LLMKube/issues/841)) ([4225da4](https://github.com/defilantech/LLMKube/commit/4225da46950ef467693300369480f69d89f57ec5))
* **foreman:** scope guard reads source extensions from GateProfile (Addresses [#839](https://github.com/defilantech/LLMKube/issues/839)) ([#842](https://github.com/defilantech/LLMKube/issues/842)) ([c36ac87](https://github.com/defilantech/LLMKube/commit/c36ac8795588f43a2560f5a0e0f375052c52817d))
* **foreman:** verify-gate Job image from GateProfile (Addresses [#839](https://github.com/defilantech/LLMKube/issues/839)) ([#843](https://github.com/defilantech/LLMKube/issues/843)) ([327dd88](https://github.com/defilantech/LLMKube/commit/327dd88e8f7f547a46f3f1ce656aa87477c73132))
* **foreman:** verify-gate Job runs resolved commands for non-Go profiles (Addresses [#839](https://github.com/defilantech/LLMKube/issues/839)) ([#844](https://github.com/defilantech/LLMKube/issues/844)) ([84994fd](https://github.com/defilantech/LLMKube/commit/84994fd0283a92faf182b0761f66e83ad3735eea))
* **inferenceservice:** speculativeDecoding for llama.cpp MTP/draft (Fixes [#502](https://github.com/defilantech/LLMKube/issues/502)) ([#827](https://github.com/defilantech/LLMKube/issues/827)) ([564726a](https://github.com/defilantech/LLMKube/commit/564726a773e06a2eab8fb2951836ca2891dd7a50))
* **router:** optional backend displayName for /v1/models id (Fixes [#792](https://github.com/defilantech/LLMKube/issues/792)) ([#826](https://github.com/defilantech/LLMKube/issues/826)) ([7090f83](https://github.com/defilantech/LLMKube/commit/7090f832557e9c520cb5e3a25a92276f026add2f))
* **router:** Prometheus metrics + OTel spans for routing decisions (Addresses [#433](https://github.com/defilantech/LLMKube/issues/433)) ([#834](https://github.com/defilantech/LLMKube/issues/834)) ([b8fa96d](https://github.com/defilantech/LLMKube/commit/b8fa96d52e5cd73e3d3b9a8dfa210be8b3f5f5dd))


### Bug Fixes

* **foreman:** scope guard skips check on zero-Go-file diffs; NUL-safe git status (Fixes [#800](https://github.com/defilantech/LLMKube/issues/800)) ([#823](https://github.com/defilantech/LLMKube/issues/823)) ([92e5501](https://github.com/defilantech/LLMKube/commit/92e5501b0faaf85d348f7dcfcb2bab17f5269e4e))


### Documentation

* **examples:** spot-capacity GPU NodePool for Foreman gate Jobs (Fixes [#659](https://github.com/defilantech/LLMKube/issues/659)) ([#824](https://github.com/defilantech/LLMKube/issues/824)) ([9fa4846](https://github.com/defilantech/LLMKube/commit/9fa4846338ac6bd84c0f7ae57bb1da2d6cb49231))
* Karpenter GPU autoscaling guide (Fixes [#658](https://github.com/defilantech/LLMKube/issues/658)) ([#825](https://github.com/defilantech/LLMKube/issues/825)) ([2d586ef](https://github.com/defilantech/LLMKube/commit/2d586efecb539e236b387609974e73f270cea18e))

## [0.8.16](https://github.com/defilantech/LLMKube/compare/v0.8.15...v0.8.16) (2026-06-24)


### Bug Fixes

* derive BTP perRetry timeout from configured router timeout (Fixes [#817](https://github.com/defilantech/LLMKube/issues/817)) ([#818](https://github.com/defilantech/LLMKube/issues/818)) ([5c41d1e](https://github.com/defilantech/LLMKube/commit/5c41d1e42406df3c3942cb8697e67a7be7ae6b32))
* **foreman:** retry transient SSE/transport errors in the OAI client ([#815](https://github.com/defilantech/LLMKube/issues/815)) ([#816](https://github.com/defilantech/LLMKube/issues/816)) ([1bf8d3d](https://github.com/defilantech/LLMKube/commit/1bf8d3dabcfee3d78d2d19cae19bf3cac84f233f))


### Documentation

* **readme:** lead hero with heterogeneous hardware + Foreman; add AMD to comparison ([#820](https://github.com/defilantech/LLMKube/issues/820)) ([1439ae5](https://github.com/defilantech/LLMKube/commit/1439ae546b82a6635e35b32c959ac3952a801e3d))

## [0.8.15](https://github.com/defilantech/LLMKube/compare/v0.8.14...v0.8.15) (2026-06-23)


### Features

* **foreman:** reviewer.md single source of truth for reviewer prompts ([#804](https://github.com/defilantech/LLMKube/issues/804)) ([#812](https://github.com/defilantech/LLMKube/issues/812)) ([7b62b17](https://github.com/defilantech/LLMKube/commit/7b62b1766eb46693d122b6f3d753a94c9fb35ac5))


### Bug Fixes

* **foreman:** make the verify-gate bite check actually run, enable by default ([#805](https://github.com/defilantech/LLMKube/issues/805)) ([acbe631](https://github.com/defilantech/LLMKube/commit/acbe631b5ba28982ba6e08a526cfe64c53095797))
* **metrics:** remove inert InferenceTTFT and InferenceRequestErrors metrics ([#786](https://github.com/defilantech/LLMKube/issues/786)) ([#810](https://github.com/defilantech/LLMKube/issues/810)) ([9e42217](https://github.com/defilantech/LLMKube/commit/9e42217fe612946c6479d90988b7909c69f1dfaf))

## [0.8.14](https://github.com/defilantech/LLMKube/compare/v0.8.13...v0.8.14) (2026-06-22)


### Features

* add defaultRouteStrategy with BackendNameMatch to ModelRouter ([#791](https://github.com/defilantech/LLMKube/issues/791)) ([b7da779](https://github.com/defilantech/LLMKube/commit/b7da779b3eac8ba76a376ef3e49596759831ffbe))
* add topologySpreadConstraints and affinity to InferenceService ([#793](https://github.com/defilantech/LLMKube/issues/793)) ([#794](https://github.com/defilantech/LLMKube/issues/794)) ([0a24fed](https://github.com/defilantech/LLMKube/commit/0a24fed918bda02198ff0fa2a7181a9935043bbb))
* **foreman:** bite check in the verify-gate Job (reject non-biting tests) ([#803](https://github.com/defilantech/LLMKube/issues/803)) ([6f14b43](https://github.com/defilantech/LLMKube/commit/6f14b432f34c73f341dfc08ddcb0f5d6f7de8537))
* **foreman:** reviewer rubric checks for test/prod fidelity (real values + wired-up) ([#802](https://github.com/defilantech/LLMKube/issues/802)) ([4353f3a](https://github.com/defilantech/LLMKube/commit/4353f3adf9492e43b2e4684830cc466ffd2046af))


### Bug Fixes

* **chart:** disable model cache when modelCache.enabled is false ([#801](https://github.com/defilantech/LLMKube/issues/801)) ([638663b](https://github.com/defilantech/LLMKube/commit/638663bb396001d5bcef1529afe3d980fb85b7af))

## [0.8.13](https://github.com/defilantech/LLMKube/compare/v0.8.12...v0.8.13) (2026-06-21)


### Bug Fixes

* **metal-agent:** register llamacpp runtime alias for llama.cpp executor ([#785](https://github.com/defilantech/LLMKube/issues/785)) ([73b7c90](https://github.com/defilantech/LLMKube/commit/73b7c90575affde62f7564e28e97699e1ff556a1))

## [0.8.12](https://github.com/defilantech/LLMKube/compare/v0.8.11...v0.8.12) (2026-06-21)


### Features

* **cli:** download heartbeat for llmkube deploy --wait ([#719](https://github.com/defilantech/LLMKube/issues/719)) ([#780](https://github.com/defilantech/LLMKube/issues/780)) ([e6f9774](https://github.com/defilantech/LLMKube/commit/e6f9774816177a36136877dc0a31ffc63021179a))
* **cli:** make cache list per-InferenceService cache aware ([#731](https://github.com/defilantech/LLMKube/issues/731)) ([#767](https://github.com/defilantech/LLMKube/issues/767)) ([d03c9ee](https://github.com/defilantech/LLMKube/commit/d03c9eed3727639a322d7143fe6ec993505fc66d))
* **controller:** shield inference pods from disruption during startup ([#660](https://github.com/defilantech/LLMKube/issues/660)) ([#781](https://github.com/defilantech/LLMKube/issues/781)) ([370084a](https://github.com/defilantech/LLMKube/commit/370084a64282e848cc7238077272c354a8fa01ca))
* **foreman:** codegen-drift check in the coder fast gate ([#775](https://github.com/defilantech/LLMKube/issues/775)) ([#778](https://github.com/defilantech/LLMKube/issues/778)) ([b04a28d](https://github.com/defilantech/LLMKube/commit/b04a28dcbd0660c4c21e36bedc17a83a0e62620b))
* **metal-agent:** event-driven endpoint withdrawal/recovery on health transitions ([#662](https://github.com/defilantech/LLMKube/issues/662)) ([#771](https://github.com/defilantech/LLMKube/issues/771)) ([7848d18](https://github.com/defilantech/LLMKube/commit/7848d1803be8322855d2635954f2afbe4dbc3cef))
* **metal-agent:** honor spec.runtime per-CR for multi-runtime dispatch ([#525](https://github.com/defilantech/LLMKube/issues/525)) ([#783](https://github.com/defilantech/LLMKube/issues/783)) ([aa210c3](https://github.com/defilantech/LLMKube/commit/aa210c346f8ae06742fb29f3ecc0f9d7e9247528))
* **metrics:** TTFT histogram, request error counter, vLLM metrics flag ([#409](https://github.com/defilantech/LLMKube/issues/409)) ([#769](https://github.com/defilantech/LLMKube/issues/769)) ([563b0c9](https://github.com/defilantech/LLMKube/commit/563b0c9f96a176f471ca45d4aade64f0aa3022b6))


### Bug Fixes

* **controller:** make checkAcceleratorAvailability DRA-aware ([#754](https://github.com/defilantech/LLMKube/issues/754)) ([#776](https://github.com/defilantech/LLMKube/issues/776)) ([804063b](https://github.com/defilantech/LLMKube/commit/804063b8339b74a409fd7ee037390993b8de52a0))
* **controller:** preserve agent-written schedulingStatus on reconcile ([#643](https://github.com/defilantech/LLMKube/issues/643)) ([#774](https://github.com/defilantech/LLMKube/issues/774)) ([4321028](https://github.com/defilantech/LLMKube/commit/4321028391b609cadcad5584d95df304150ec451))
* **controller:** reconcileService updates existing Service on endpoint changes ([#720](https://github.com/defilantech/LLMKube/issues/720)) ([#773](https://github.com/defilantech/LLMKube/issues/773)) ([70222ae](https://github.com/defilantech/LLMKube/commit/70222aed216b38d042212f1553cac72024f8d48c))
* **metal-agent:** clear SchedulingStatus on memory-check-pass ([#777](https://github.com/defilantech/LLMKube/issues/777)) ([#779](https://github.com/defilantech/LLMKube/issues/779)) ([ed1c4eb](https://github.com/defilantech/LLMKube/commit/ed1c4eb2dc4012d56440c8225cff950f0055d7f4))
* **metal-agent:** prevent zero-byte stub files from failed model downloads ([#642](https://github.com/defilantech/LLMKube/issues/642)) ([#772](https://github.com/defilantech/LLMKube/issues/772)) ([d737e47](https://github.com/defilantech/LLMKube/commit/d737e47677798311754e56119e4ef570778e573e))

## [0.8.11](https://github.com/defilantech/LLMKube/compare/v0.8.10...v0.8.11) (2026-06-20)


### Features

* **ci:** publish Helm charts as OCI artifacts to GHCR ([#758](https://github.com/defilantech/LLMKube/issues/758)) ([da07772](https://github.com/defilantech/LLMKube/commit/da07772cdfdfb273afa3cdad6966d19763981d3f))
* **foreman:** add unit-test tier to coder gate ([#763](https://github.com/defilantech/LLMKube/issues/763)) ([dfb3d75](https://github.com/defilantech/LLMKube/commit/dfb3d757380075c489c485298b4c2efa21954e4d))
* **foreman:** per-Agent contextStrategy with session mode (stable cache-friendly prefix) ([#757](https://github.com/defilantech/LLMKube/issues/757)) ([3b1ea1c](https://github.com/defilantech/LLMKube/commit/3b1ea1c1e417424e76f39266501334680071eed8))


### Bug Fixes

* **ci:** pin GitHub Actions to commit SHAs in helm-chart workflow ([#751](https://github.com/defilantech/LLMKube/issues/751)) ([e1a5b9e](https://github.com/defilantech/LLMKube/commit/e1a5b9ebc47e0c4118c7a487e1a59f3fbf9739b4))
* **foreman:** scope coder-gate golangci-lint cache per workspace ([#760](https://github.com/defilantech/LLMKube/issues/760)) ([cee04e8](https://github.com/defilantech/LLMKube/commit/cee04e8d58b4e0a6cb5c548313c07c36cb7d6050))
* **router:** inject backend Model on dispatch so fallback chains degrade ([#766](https://github.com/defilantech/LLMKube/issues/766)) ([bee7f1c](https://github.com/defilantech/LLMKube/commit/bee7f1cf6f31526dca957937e69dcb1749715736))


### Documentation

* add Strix Halo node onboarding quickstart ([#724](https://github.com/defilantech/LLMKube/issues/724)) ([b1859f0](https://github.com/defilantech/LLMKube/commit/b1859f0e4f87d84eb3d9c79233b1aea45a24a3f7))

## [0.8.10](https://github.com/defilantech/LLMKube/compare/v0.8.9...v0.8.10) (2026-06-20)


### Bug Fixes

* **crd:** guard GPU resourceClaims/resourceName CEL rule against absent field ([#753](https://github.com/defilantech/LLMKube/issues/753)) ([26be1aa](https://github.com/defilantech/LLMKube/commit/26be1aa3fec2a13fd001098b8df91e1b91716e5d))

## [0.8.9](https://github.com/defilantech/LLMKube/compare/v0.8.8...v0.8.9) (2026-06-19)


### Features

* add vulkan accelerator enum and make readiness-check Vulkan-aware ([#735](https://github.com/defilantech/LLMKube/issues/735)) ([76cf370](https://github.com/defilantech/LLMKube/commit/76cf3706ac50fb3ac65ef8537c923e79ac6e3aa0))
* **cli:** add --node-port to pin a stable NodePort on InferenceService ([#737](https://github.com/defilantech/LLMKube/issues/737)) ([a6c1a03](https://github.com/defilantech/LLMKube/commit/a6c1a03002bdc8eac75c93c3ae36158a077fe9e5))
* **cli:** add `llmkube scale` subcommand to scale InferenceService replicas ([#736](https://github.com/defilantech/LLMKube/issues/736)) ([bdb89f8](https://github.com/defilantech/LLMKube/commit/bdb89f898bc31f00b714b05b4e2b5960b7db304d))
* **controller:** vendor-neutral DRA (resource.k8s.io/v1) scheduling for InferenceService ([#750](https://github.com/defilantech/LLMKube/issues/750)) ([6eb0f27](https://github.com/defilantech/LLMKube/commit/6eb0f27d9b2e4c06b41af5855e7135ca5d7edc02))
* **foreman:** deterministic coder verification gate with feedback loop ([#749](https://github.com/defilantech/LLMKube/issues/749)) ([8cf3295](https://github.com/defilantech/LLMKube/commit/8cf32956b4b448bb2ae37e4ff048e532e6668663))
* **foreman:** loop convergence forcing (EditFreeStreak + final-turns submit) ([#741](https://github.com/defilantech/LLMKube/issues/741)) ([cd3f068](https://github.com/defilantech/LLMKube/commit/cd3f068d7557a5e228696e87d7abe594ff549810))


### Bug Fixes

* **cli:** correct --node-port help text and add NodePort test coverage ([#742](https://github.com/defilantech/LLMKube/issues/742)) ([ef55900](https://github.com/defilantech/LLMKube/commit/ef55900d04002fef4999e294919428c62a6caded))
* **controller:** honor GPU resourceName override in checkAcceleratorAvailability ([#747](https://github.com/defilantech/LLMKube/issues/747)) ([5aa3152](https://github.com/defilantech/LLMKube/commit/5aa3152b062f9a5b5e459681c46360c295e43a28))
* **controller:** honor RouterRule.Timeout in gateway-mode AIGatewayRoute generation ([#748](https://github.com/defilantech/LLMKube/issues/748)) ([1978a72](https://github.com/defilantech/LLMKube/commit/1978a722d81be96b3f6e57bfeb7f41a2792cccf0))
* **foreman:** make install-foreman-agent produce a working plist ([#743](https://github.com/defilantech/LLMKube/issues/743)) ([b946fef](https://github.com/defilantech/LLMKube/commit/b946fef0e7c4c910554f5459ccf7308c1eaa9600))
* **foreman:** scope-overlap rail rescues honest paraphrase from false NO-GO ([#746](https://github.com/defilantech/LLMKube/issues/746)) ([00ae36e](https://github.com/defilantech/LLMKube/commit/00ae36e813f625b041f57c8c8a9ee90798a12d31))

## [0.8.8](https://github.com/defilantech/LLMKube/compare/v0.8.7...v0.8.8) (2026-06-17)


### Features

* AMD/Vulkan runtime image selection (hardware.gpu.runtime) ([#727](https://github.com/defilantech/LLMKube/issues/727)) ([1a4544f](https://github.com/defilantech/LLMKube/commit/1a4544fe54de673bb93443dd4971c35875cef017))
* **crd:** make GPU resource name configurable to support AMD/Vulkan/Intel scheduling ([#709](https://github.com/defilantech/LLMKube/issues/709)) ([c88becf](https://github.com/defilantech/LLMKube/commit/c88becfdd9d25a0763a16d536403c6615fcbb313))
* **gateway:** active HTTP health checks on the ModelRouter BTP for fast backend ejection ([#662](https://github.com/defilantech/LLMKube/issues/662)) ([#704](https://github.com/defilantech/LLMKube/issues/704)) ([ba99060](https://github.com/defilantech/LLMKube/commit/ba990606b1b9cc776d491337d8e85883e2e4b8bc))
* **gateway:** event-driven route-level ejection of unhealthy backends ([#662](https://github.com/defilantech/LLMKube/issues/662)) ([#706](https://github.com/defilantech/LLMKube/issues/706)) ([815f2bf](https://github.com/defilantech/LLMKube/commit/815f2bf9aed37e9098c23bc40941fe0b22347f1b))
* **gateway:** gateway-scoped audit access log + fail-loud auditLog in Gateway mode (2c) ([#703](https://github.com/defilantech/LLMKube/issues/703)) ([b874b5e](https://github.com/defilantech/LLMKube/commit/b874b5e0eda49f9ee152cd2ae1bb8d8a4c923bfd))
* **gateway:** header-only data-classification routing + fail-closed sensitive guard (2e-core) ([#707](https://github.com/defilantech/LLMKube/issues/707)) ([0249665](https://github.com/defilantech/LLMKube/commit/02496656d109fb5be33bf9ec93186b141610acca))
* **gateway:** InferenceService Envoy AI Gateway exposure (MVP) ([#692](https://github.com/defilantech/LLMKube/issues/692)) ([3b095dc](https://github.com/defilantech/LLMKube/commit/3b095dc7b0ce6cfb50f6691db4560cb9a4a47cca))
* **gateway:** ModelRouter dataPlane Gateway mode with cross-tier failover (2a) ([#693](https://github.com/defilantech/LLMKube/issues/693)) ([2842634](https://github.com/defilantech/LLMKube/commit/2842634b9059fbec67815f2b64c283f4c456162c))
* **gateway:** ModelRouter JWT authentication via SecurityPolicy (2d-core) ([#695](https://github.com/defilantech/LLMKube/issues/695)) ([73a2ea9](https://github.com/defilantech/LLMKube/commit/73a2ea9493b9c261a0e91c6c610d3820f088bc03))
* **gateway:** ModelRouter per-team model allowlists via SecurityPolicy authorization (2d.2) ([#702](https://github.com/defilantech/LLMKube/issues/702)) ([94428b4](https://github.com/defilantech/LLMKube/commit/94428b4df745e1ce1b163971a45a42be2aa92de8))
* **gateway:** ModelRouter token budgets and 429 enforcement (2b) ([#694](https://github.com/defilantech/LLMKube/issues/694)) ([627e85a](https://github.com/defilantech/LLMKube/commit/627e85ac1e9d46a0afbd35b186ae970fe749d168))
* **metal-agent:** withdraw endpoint when runtime is unhealthy ([#662](https://github.com/defilantech/LLMKube/issues/662)) ([#705](https://github.com/defilantech/LLMKube/issues/705)) ([5ed9395](https://github.com/defilantech/LLMKube/commit/5ed9395af9de8aa206c55a6a584d3c5a32a0b197))
* **selfupdate:** bound download size + GC old agent versions ([#690](https://github.com/defilantech/LLMKube/issues/690)) ([5205a62](https://github.com/defilantech/LLMKube/commit/5205a62f5158725816e7a6b0e300aa988b4b6ff2))
* **webhook:** ModelRouter validating webhook for apply-time honest-boundary rejection ([#708](https://github.com/defilantech/LLMKube/issues/708)) ([13d9321](https://github.com/defilantech/LLMKube/commit/13d93216f2c1ed7a6ce6862d359bb367d4f653c2))


### Bug Fixes

* **cache:** restore shared model cache as the default (perService becomes opt-in) ([#732](https://github.com/defilantech/LLMKube/issues/732)) ([44ab7dc](https://github.com/defilantech/LLMKube/commit/44ab7dc34687e44ca3b0ad9fdc20922b54e5cb86))
* per-node model cache so GPU on a second node can schedule ([#728](https://github.com/defilantech/LLMKube/issues/728)) ([#729](https://github.com/defilantech/LLMKube/issues/729)) ([79bccce](https://github.com/defilantech/LLMKube/commit/79bccce3b4445914d7d62b43c2cad0115e310d0d))


### Documentation

* DGX Spark (GB10) on MicroK8s setup guide ([#717](https://github.com/defilantech/LLMKube/issues/717)) ([bf7d7a7](https://github.com/defilantech/LLMKube/commit/bf7d7a7cc456b2f0aa7641c68af016567d4289c2))
* fix DGX Spark guide for ARM64 (GPU operator + GB10 image) ([#718](https://github.com/defilantech/LLMKube/issues/718)) ([45a4237](https://github.com/defilantech/LLMKube/commit/45a42372a763a888958c3e4a83ed188c1188c584))
* proposal for owned AMD/Vulkan runtime image and build pipeline ([#726](https://github.com/defilantech/LLMKube/issues/726)) ([3a1a150](https://github.com/defilantech/LLMKube/commit/3a1a150a1ae844951771ff3b25a2034ea1b5fe85))

## [0.8.7](https://github.com/defilantech/LLMKube/compare/v0.8.6...v0.8.7) (2026-06-14)


### Features

* **foreman:** validating webhook for Agent + AgenticTask CRs ([#685](https://github.com/defilantech/LLMKube/issues/685)) ([1935da7](https://github.com/defilantech/LLMKube/commit/1935da775dafcbb1ea25c3f6d763df42693163e7))


### Bug Fixes

* **foreman:** drop deprecated Result.Requeue in workload terminal test ([#688](https://github.com/defilantech/LLMKube/issues/688)) ([a97056c](https://github.com/defilantech/LLMKube/commit/a97056c89c27a14cd2fde0a63f2d4c49ce7c086b))

## [0.8.6](https://github.com/defilantech/LLMKube/compare/v0.8.5...v0.8.6) (2026-06-13)


### Bug Fixes

* **selfupdate:** resolve current symlink in managed-root detection ([#679](https://github.com/defilantech/LLMKube/issues/679)) ([a6e7223](https://github.com/defilantech/LLMKube/commit/a6e7223fabd5ee15fdf5905f803cfc90498734b1))

## [0.8.5](https://github.com/defilantech/LLMKube/compare/v0.8.4...v0.8.5) (2026-06-13)


### Features

* **foreman,agent:** report agent version to the cluster ([#672](https://github.com/defilantech/LLMKube/issues/672)) ([8860cb6](https://github.com/defilantech/LLMKube/commit/8860cb66f62d358e3b08351ffd9dbaf012e7fa77))
* **foreman,selfupdate:** agent self-update so approved AgentReleases roll the fleet ([#676](https://github.com/defilantech/LLMKube/issues/676)) ([5917715](https://github.com/defilantech/LLMKube/commit/59177153c3f4569fb0a48680e364077ff46431f3))
* **foreman:** add AgentRelease CRD (scaffold for managed fleet updates) ([#674](https://github.com/defilantech/LLMKube/issues/674)) ([55f7d9f](https://github.com/defilantech/LLMKube/commit/55f7d9f11899978fd42fadfda04b5f8530007118))
* **foreman:** AgentRelease rollout controller (staged, health-gated, approved) ([#675](https://github.com/defilantech/LLMKube/issues/675)) ([aa6bbd0](https://github.com/defilantech/LLMKube/commit/aa6bbd05ec156a0b4414825a7f47e3cb915a86cd))

## [0.8.4](https://github.com/defilantech/LLMKube/compare/v0.8.3...v0.8.4) (2026-06-12)


### Features

* **agent,controller:** heartbeat liveness for metal endpoint registrations ([#666](https://github.com/defilantech/LLMKube/issues/666)) ([6a8cfe8](https://github.com/defilantech/LLMKube/commit/6a8cfe8a2e8c4bbbb057e3efd9aa1d0f8e59e11c))


### Bug Fixes

* **agent:** retry endpoint registration with correct update semantics ([#664](https://github.com/defilantech/LLMKube/issues/664)) ([82cfc35](https://github.com/defilantech/LLMKube/commit/82cfc35894668600162605420c365508d135c49a))
* **foreman:** ERROR verdicts become terminal INCOMPLETE outcomes; watcher can no longer wedge ([#667](https://github.com/defilantech/LLMKube/issues/667)) ([46405b6](https://github.com/defilantech/LLMKube/commit/46405b67ea7646f367feb2bbd143e13f13b6b80e))
* **foreman:** expire stale claims so tasks survive agent death ([#669](https://github.com/defilantech/LLMKube/issues/669)) ([8af7ac6](https://github.com/defilantech/LLMKube/commit/8af7ac65e477967ff5f4f742409e3c434c5bfc7f))
* **foreman:** patchTerminal stands down when the task is no longer owned ([#670](https://github.com/defilantech/LLMKube/issues/670)) ([33af907](https://github.com/defilantech/LLMKube/commit/33af90773dc2afe7f4a581274874f33ce4e268c7))
* **foreman:** workspace reset survives read-only files from prior runs ([#671](https://github.com/defilantech/LLMKube/issues/671)) ([0a7de0d](https://github.com/defilantech/LLMKube/commit/0a7de0d1058f88a704fbb3ea28118d48e8db2345))

## [0.8.3](https://github.com/defilantech/LLMKube/compare/v0.8.2...v0.8.3) (2026-06-11)


### Features

* **foreman/loop:** support hybrid-thinking models via reasoning_content ([#651](https://github.com/defilantech/LLMKube/issues/651)) ([b178de2](https://github.com/defilantech/LLMKube/commit/b178de2ad7aaf225ec241ef2deb291cce92b10da))
* **foreman/reviewer:** computable scope-overlap check demotes drifted GO verdicts ([#648](https://github.com/defilantech/LLMKube/issues/648)) ([8afe0c1](https://github.com/defilantech/LLMKube/commit/8afe0c1813a3e4ffcb743b0821d54194aea9f40a))
* **foreman/reviewer:** demote unverifiable review verdicts to NO-GO ([#645](https://github.com/defilantech/LLMKube/issues/645)) ([188dacd](https://github.com/defilantech/LLMKube/commit/188dacd04dcb13d62fee660f55efa2dd855051ca))


### Bug Fixes

* **foreman/executor:** map reasoning-only exhaustion to INCOMPLETE ([#652](https://github.com/defilantech/LLMKube/issues/652)) ([d2f453e](https://github.com/defilantech/LLMKube/commit/d2f453ea8e2fab9aff94590d7937623b85c94a0a))
* **foreman/loop:** keep wire-stripped reasoning-only turns template-valid ([#653](https://github.com/defilantech/LLMKube/issues/653)) ([5ec14f6](https://github.com/defilantech/LLMKube/commit/5ec14f6fac87c708bf8fb94c33f96862c8740da7))

## [0.8.2](https://github.com/defilantech/LLMKube/compare/v0.8.1...v0.8.2) (2026-06-10)


### Features

* **controller:** add Model refreshPolicy + upstream drift detection ([#635](https://github.com/defilantech/LLMKube/issues/635)) ([7dc5b14](https://github.com/defilantech/LLMKube/commit/7dc5b1498a691ce5473e2ff459cb8afcf01124fd))
* **controller:** real accelerator availability check for Model status ([#230](https://github.com/defilantech/LLMKube/issues/230)) ([#610](https://github.com/defilantech/LLMKube/issues/610)) ([f8652fd](https://github.com/defilantech/LLMKube/commit/f8652fd796aae5cb5cf50556aa1fee96003fc569))
* **foreman:** add opt-in NetworkPolicy to the Foreman Helm chart ([#625](https://github.com/defilantech/LLMKube/issues/625)) ([8872b4d](https://github.com/defilantech/LLMKube/commit/8872b4da7fd7e16672b6da4f12c750b71e166e05))
* **foreman:** escalation-only reviewer emission on base NO-GO ([#639](https://github.com/defilantech/LLMKube/issues/639)) ([d596ce3](https://github.com/defilantech/LLMKube/commit/d596ce3ecbbbb15fbbd1589ec3b77234834f92db))
* **foreman:** Job execution strategy for remote-model coder/reviewer Agents ([#620](https://github.com/defilantech/LLMKube/issues/620)) ([#621](https://github.com/defilantech/LLMKube/issues/621)) ([2317ac0](https://github.com/defilantech/LLMKube/commit/2317ac03689c29d4acb8cd26c745e7da17f6f57f))
* **metal-agent:** stable host-side client proxy on a fixed port ([#406](https://github.com/defilantech/LLMKube/issues/406)) ([#608](https://github.com/defilantech/LLMKube/issues/608)) ([5b4ea34](https://github.com/defilantech/LLMKube/commit/5b4ea34acd1b4a4fbf1736aeb34c7e7b52324a5c))


### Bug Fixes

* bump Go toolchain to 1.26.4 to patch standard-library CVEs ([#626](https://github.com/defilantech/LLMKube/issues/626)) ([6d8fbb7](https://github.com/defilantech/LLMKube/commit/6d8fbb70f0b052b010856dd3ce152fd9a7f271ec))
* **controller:** recreate InferenceService Deployment on immutable selector change ([#606](https://github.com/defilantech/LLMKube/issues/606)) ([#607](https://github.com/defilantech/LLMKube/issues/607)) ([faf9151](https://github.com/defilantech/LLMKube/commit/faf915137fe5a5f9b9ec5204c77d1c13b30292a8))
* **controller:** revalidate http/https model sources in init container ([#636](https://github.com/defilantech/LLMKube/issues/636)) ([64812e5](https://github.com/defilantech/LLMKube/commit/64812e5a346c02b0a9c4a9581a9c745e505eea81))
* **foreman:** detect stale FleetNodes via heartbeat window ([#633](https://github.com/defilantech/LLMKube/issues/633)) ([515bdfe](https://github.com/defilantech/LLMKube/commit/515bdfeedcdf130ff216d8fb7e573f4a8a3c453f))
* **foreman:** harden the agent loop against false-negative INCOMPLETE terminations ([#623](https://github.com/defilantech/LLMKube/issues/623)) ([edc93e4](https://github.com/defilantech/LLMKube/commit/edc93e404c874da1e14811bed6b72ba7722b01d3))
* **foreman:** propagate Job-mode branch + commit SHA to AgenticTask status ([#634](https://github.com/defilantech/LLMKube/issues/634)) ([3586a14](https://github.com/defilantech/LLMKube/commit/3586a14154187cf718c2bcc7b44c069e84b44d6f))
* **metal-agent:** fail closed when memory admission check cannot complete ([#641](https://github.com/defilantech/LLMKube/issues/641)) ([cfe53aa](https://github.com/defilantech/LLMKube/commit/cfe53aa0282bc0e38f6a34dd7caeaa71de1b794e))


### Documentation

* **roadmap:** rewrite around the heterogeneous sovereign fleet thesis + milestones ([#632](https://github.com/defilantech/LLMKube/issues/632)) ([d98b257](https://github.com/defilantech/LLMKube/commit/d98b257d8ae4880448ecbb74cba566f2763b7fa8))

## [0.8.1](https://github.com/defilantech/LLMKube/compare/v0.8.0...v0.8.1) (2026-06-01)


### ⚠ BREAKING CHANGES

* **foreman:** Agent.spec.requestTimeoutSeconds changes meaning from a per-request HTTP timeout to a loop-wide wall-clock budget, and its default moves from 600 to 3600. The former per-request bound is now the new Agent.spec.requestTurnTimeoutSeconds (default 120). Re-apply your Agent CRs after upgrade so existing Agents pick up explicit values.

### Features

* **inferenceservice:** typed spec.ropeScaling for RoPE/YaRN context extension ([#507](https://github.com/defilantech/LLMKube/issues/507)) ([#600](https://github.com/defilantech/LLMKube/issues/600)) ([a554aee](https://github.com/defilantech/LLMKube/commit/a554aeef1e8f76d3d06d00b91ac779ef563c2000))


### Bug Fixes

* **foreman:** recover orphaned phase=Running tasks on agent restart ([#542](https://github.com/defilantech/LLMKube/issues/542)) ([#598](https://github.com/defilantech/LLMKube/issues/598)) ([6dd2c44](https://github.com/defilantech/LLMKube/commit/6dd2c445fbec7d85b32dec67169de8339b6ec0e5))
* **foreman:** split per-turn timeout from loop-wide budget ([#532](https://github.com/defilantech/LLMKube/issues/532)) ([#602](https://github.com/defilantech/LLMKube/issues/602)) ([41e7663](https://github.com/defilantech/LLMKube/commit/41e7663cb25a64a967feb56ec9de49be4ca98c9c))
* **foreman:** warm-path reviewer scheduling on macOS ([#578](https://github.com/defilantech/LLMKube/issues/578), [#579](https://github.com/defilantech/LLMKube/issues/579)) ([#597](https://github.com/defilantech/LLMKube/issues/597)) ([a94d1ef](https://github.com/defilantech/LLMKube/commit/a94d1efec9cb796a4e985eb92964925182a20ac0))
* **metal-agent:** prefer routable interface for host-IP auto-detect ([#526](https://github.com/defilantech/LLMKube/issues/526)) ([#599](https://github.com/defilantech/LLMKube/issues/599)) ([c780795](https://github.com/defilantech/LLMKube/commit/c78079503529538abf0c05aa283957b4e6b8d29a))


### Documentation

* **foreman:** absolute paths in overview README cross-refs (fix llmkube-web prerender) ([#596](https://github.com/defilantech/LLMKube/issues/596)) ([b5f6f94](https://github.com/defilantech/LLMKube/commit/b5f6f94b6a1cc031fc4a758ca8e2ab66b35a88e9))
* **foreman:** move docs/foreman to docs/site/foreman + register in site nav ([#594](https://github.com/defilantech/LLMKube/issues/594)) ([9fd85bb](https://github.com/defilantech/LLMKube/commit/9fd85bbe3f4bd2ec9135f71925ba677433b8adc2))


### Miscellaneous

* pin next release to 0.8.1 (Release-As) ([#605](https://github.com/defilantech/LLMKube/issues/605)) ([a876cc6](https://github.com/defilantech/LLMKube/commit/a876cc69ee7bda878b2f916a9e2fe1a28dfd6f50))

## [0.8.0](https://github.com/defilantech/LLMKube/compare/v0.7.12...v0.8.0) (2026-05-28)


### Features

* **foreman/api:** structured AgenticTaskFailureReason taxonomy ([#565](https://github.com/defilantech/LLMKube/issues/565)) ([6e72e85](https://github.com/defilantech/LLMKube/commit/6e72e8599a4e6d97e44e026cbc1194df064fc65c))
* **foreman/loop:** observation masking for context-window management ([#563](https://github.com/defilantech/LLMKube/issues/563)) ([d17c3e0](https://github.com/defilantech/LLMKube/commit/d17c3e070416354fdfcc9b39c125f79603abea0d))
* **foreman/loop:** stuck-loop detector with nudge-then-force protocol ([#544](https://github.com/defilantech/LLMKube/issues/544)) ([#569](https://github.com/defilantech/LLMKube/issues/569)) ([2172ece](https://github.com/defilantech/LLMKube/commit/2172ece33486c1a0a0c0b71cd4199b5d1f593854))
* **foreman/reviewer:** fetch_issue tool replaces gh issue view subshell ([#581](https://github.com/defilantech/LLMKube/issues/581)) ([0253e43](https://github.com/defilantech/LLMKube/commit/0253e430f02a6d96a8a1ff05597dfb926aa0d411))
* **foreman/tools:** distinguish whitelist-excluded from unknown tool calls ([#564](https://github.com/defilantech/LLMKube/issues/564)) ([089e9ca](https://github.com/defilantech/LLMKube/commit/089e9ca5dd0dcfa9513eda09634f5030d007a707))
* **foreman/v0.2:** hybrid cloud reviewer Agent + sovereignty toggles ([#553](https://github.com/defilantech/LLMKube/issues/553)) ([65a7cb8](https://github.com/defilantech/LLMKube/commit/65a7cb874a492e9eba28888a95c600ebf6789d44))
* **foreman/v0.2:** WorkloadSpec.reviewerAgentRefs (plural) + third pipeline stage ([#551](https://github.com/defilantech/LLMKube/issues/551)) ([831ae8c](https://github.com/defilantech/LLMKube/commit/831ae8c501e6485d234acbd0b1aab2b34af8faf5))
* **foreman:** add repo-map localization for coder Agents ([#560](https://github.com/defilantech/LLMKube/issues/560)) ([#566](https://github.com/defilantech/LLMKube/issues/566)) ([f6bf8c0](https://github.com/defilantech/LLMKube/commit/f6bf8c08db5466bd5ed222c8bc4d009d6ddb1c3a))
* **foreman:** AgenticTask branches include workload name ([#573](https://github.com/defilantech/LLMKube/issues/573)) ([#574](https://github.com/defilantech/LLMKube/issues/574)) ([2986906](https://github.com/defilantech/LLMKube/commit/2986906fc33b09932f03240bf0c1220b499e5a87))
* **foreman:** executor fetches GitHub issue body when payload prompt is empty ([#571](https://github.com/defilantech/LLMKube/issues/571)) ([#572](https://github.com/defilantech/LLMKube/issues/572)) ([2b5bd31](https://github.com/defilantech/LLMKube/commit/2b5bd318ad897c90679f2ac0e378a30e07a8425f))
* **foreman:** post-M4 stability follow-ups for v5-batch readiness ([#535](https://github.com/defilantech/LLMKube/issues/535)) ([a841612](https://github.com/defilantech/LLMKube/commit/a841612b07bc2cbc57cda2383a1846976bdfff22))
* **foreman:** v0.4 reviewer agent — tool-using reviewer with sharpened prompt + structured findings ([#575](https://github.com/defilantech/LLMKube/issues/575)) ([#576](https://github.com/defilantech/LLMKube/issues/576)) ([06091a9](https://github.com/defilantech/LLMKube/commit/06091a9e78922ee091a8cb9063732b4515626140))
* **foreman:** workspace-scoped bash + WORKSPACE_ROOT contract ([#567](https://github.com/defilantech/LLMKube/issues/567)) ([#568](https://github.com/defilantech/LLMKube/issues/568)) ([061eb41](https://github.com/defilantech/LLMKube/commit/061eb4100d3055d236fe04f42cb079dd08af9631))
* **gpu:** add Intel GPU (oneAPI/SYCL) support across controller, CLI, docs, and e2e ([#557](https://github.com/defilantech/LLMKube/issues/557)) ([741ef5d](https://github.com/defilantech/LLMKube/commit/741ef5db256055a66cda0532c9272f98b96b5568))
* **metal-agent:** InferenceService name allowlist for multi-Mac fleets ([#555](https://github.com/defilantech/LLMKube/issues/555)) ([67361f3](https://github.com/defilantech/LLMKube/commit/67361f385256766969fc65d5994e169609f597d4))


### Bug Fixes

* **foreman/build:** include gate_job_template.yaml in Docker context ([#554](https://github.com/defilantech/LLMKube/issues/554)) ([def535d](https://github.com/defilantech/LLMKube/commit/def535d3da8e28fa6d9eeba798d1885a182d176c))
* **foreman/executor:** resolve InferenceService port from live Endpoints, not stale install-time override ([#550](https://github.com/defilantech/LLMKube/issues/550)) ([4351608](https://github.com/defilantech/LLMKube/commit/43516088c7cd3af704e51e411b9e3bd657fd307c))
* **foreman/executor:** route reviewer-role GO through modelDecidedResult ([#545](https://github.com/defilantech/LLMKube/issues/545)) ([16943a5](https://github.com/defilantech/LLMKube/commit/16943a5814eeeb7bac897b2e816cea51f4004bc2))
* **foreman/loop:** force-terminate returns clean Terminal envelope ([#544](https://github.com/defilantech/LLMKube/issues/544) follow-up) ([#570](https://github.com/defilantech/LLMKube/issues/570)) ([19500c9](https://github.com/defilantech/LLMKube/commit/19500c9a36fb87d390eab93204ca6a69499705a6))
* **foreman/oai:** always emit content on non-assistant messages ([#562](https://github.com/defilantech/LLMKube/issues/562)) ([f6dc8e1](https://github.com/defilantech/LLMKube/commit/f6dc8e16f734808baa441540fa5e26f402c947bf))
* **foreman/reviewer:** ground-truth filesTouched + bump qwen maxTurns + tighten confabulation defenses ([#584](https://github.com/defilantech/LLMKube/issues/584)) ([b3e21f0](https://github.com/defilantech/LLMKube/commit/b3e21f096fd61be674dc10b7843a56898a6e094a))
* **foreman/reviewer:** ground-truth issueAsk + cap qwen Section D ([#587](https://github.com/defilantech/LLMKube/issues/587)) ([b66006c](https://github.com/defilantech/LLMKube/commit/b66006c8234b867fa60edbea0cc75004abcf00eb))
* **foreman/reviewer:** role-aware stuck-loop detector + non-empty reviewer user prompt (rerun-7 follow-up) ([#577](https://github.com/defilantech/LLMKube/issues/577)) ([19590f6](https://github.com/defilantech/LLMKube/commit/19590f64c08522fb1d924e23cb934fd47e376783))
* **foreman/tools:** cmd.WaitDelay + process-group kill so BashTool can't deadlock on grandchild-held pipes ([#547](https://github.com/defilantech/LLMKube/issues/547)) ([c12f6f8](https://github.com/defilantech/LLMKube/commit/c12f6f82674f5167fbc6022315c4b2530d3c7106))
* **foreman:** cascade + Workload rollup gate on phase AND verdict, not phase alone ([#548](https://github.com/defilantech/LLMKube/issues/548)) ([1b72a7c](https://github.com/defilantech/LLMKube/commit/1b72a7c9d4d5545eab74a2a15b2422335cd9ead4))


### Documentation

* **foreman:** v0.8.0 release-prep docs + README Foreman section ([#591](https://github.com/defilantech/LLMKube/issues/591)) ([5e41df1](https://github.com/defilantech/LLMKube/commit/5e41df1628311a416765468bf22a28dc2e9d0790))
* mention make lint-all in AGENTS.md and CONTRIBUTING.md ([#588](https://github.com/defilantech/LLMKube/issues/588)) ([39da983](https://github.com/defilantech/LLMKube/commit/39da983792b93a6ec13d0b44eab7ff71003115e5))


### Miscellaneous

* release Foreman debut as 0.8.0 (take 2) ([#593](https://github.com/defilantech/LLMKube/issues/593)) ([a8f0368](https://github.com/defilantech/LLMKube/commit/a8f036884c9c973af52162260315945e805f7fa2))

## [0.7.12](https://github.com/defilantech/LLMKube/compare/v0.7.11...v0.7.12) (2026-05-24)


### Features

* **foreman/m6:** Workload reconciler with stub planner (explicit pipeline + issue-batch shortcut) ([#533](https://github.com/defilantech/LLMKube/issues/533)) ([dbdcd46](https://github.com/defilantech/LLMKube/commit/dbdcd46e5ee1578f6b0be02ac3bf270d3935d7e1))


### Bug Fixes

* **foreman/m4:** gate Job honors payload.branch + clones from --git-remote-url ([#529](https://github.com/defilantech/LLMKube/issues/529)) ([905a269](https://github.com/defilantech/LLMKube/commit/905a2698a922641a8cd64ce6bd81e18ff7ecb339))
* **foreman:** chart wires --workspace-dir + tightens docs for native-mode required values ([#534](https://github.com/defilantech/LLMKube/issues/534)) ([1c43c69](https://github.com/defilantech/LLMKube/commit/1c43c69fa257ae1d2cb8aecada54831e815e2780))

## [0.7.11](https://github.com/defilantech/LLMKube/compare/v0.7.10...v0.7.11) (2026-05-23)


### Bug Fixes

* **foreman:** drop chart-level subchart dep on llmkube (unblock v0.7.11 chart-releaser) ([#519](https://github.com/defilantech/LLMKube/issues/519)) ([207ddc6](https://github.com/defilantech/LLMKube/commit/207ddc64f82e0243da96bdd73e1b5d949f991041))

## [0.7.10](https://github.com/defilantech/LLMKube/compare/v0.7.9...v0.7.10) (2026-05-23)


### Features

* add --llama-server-port for a fixed llama-server runtime port ([#499](https://github.com/defilantech/LLMKube/issues/499)) ([cc30b0d](https://github.com/defilantech/LLMKube/commit/cc30b0dbd5cc8493547f3a251c11ad02d391aa58))
* add make lint-all target for cross-arch linting ([#508](https://github.com/defilantech/LLMKube/issues/508)) ([f57dd5b](https://github.com/defilantech/LLMKube/commit/f57dd5b0f5178a9c5d6e284a7f1bd5e36f1b282d))
* capability-aware scheduler + AgenticTaskWatcher + stub executor (Foreman v0.1 M2) ([#504](https://github.com/defilantech/LLMKube/issues/504)) ([74b3d6e](https://github.com/defilantech/LLMKube/commit/74b3d6e1c47915ff1b7a6ac1025acd035f28cce7))
* **foreman:** gate-role Agent on a verifier node (M4) ([#518](https://github.com/defilantech/LLMKube/issues/518)) ([40a340e](https://github.com/defilantech/LLMKube/commit/40a340e09f3e1845b0ad5bc0b549985fd0d92ab1))
* **foreman:** native agent loop + Agent CRD + coder role on M5 Max (M3) ([#509](https://github.com/defilantech/LLMKube/issues/509)) ([6661343](https://github.com/defilantech/LLMKube/commit/666134373653bc621bf0c411db300f61f83f447b))
* scaffold Foreman as an opt-in add-on (M0 + M1) ([#501](https://github.com/defilantech/LLMKube/issues/501)) ([cd40491](https://github.com/defilantech/LLMKube/commit/cd404914cc443eab43e16a9dfbf32c47171d2960))


### Bug Fixes

* report Stopped phase when InferenceService.spec.replicas=0 on Metal path ([#498](https://github.com/defilantech/LLMKube/issues/498)) ([7787239](https://github.com/defilantech/LLMKube/commit/77872395deda1ec5ce89d61c12de62cedd998968))


### Documentation

* add AGENTS.md ([#496](https://github.com/defilantech/LLMKube/issues/496)) ([89d3766](https://github.com/defilantech/LLMKube/commit/89d3766ba5a43726fdf89b0fbe61caf7bacb75dc))
* bump broken bartowski phi-4-mini URL to renamed repo ([#514](https://github.com/defilantech/LLMKube/issues/514)) ([9f15d98](https://github.com/defilantech/LLMKube/commit/9f15d9891ddc32e118f55b378f8e357e2e7e4d14))
* **macos-metal:** derive curl port from Endpoints (follow-up to [#513](https://github.com/defilantech/LLMKube/issues/513)) ([#515](https://github.com/defilantech/LLMKube/issues/515)) ([83085c2](https://github.com/defilantech/LLMKube/commit/83085c218ff17c2e0a995110b090aca75aa9e99f))
* **macos-metal:** replace broken port-forward step with host-localhost curl ([#513](https://github.com/defilantech/LLMKube/issues/513)) ([0f7f7a7](https://github.com/defilantech/LLMKube/commit/0f7f7a7c903660272b53d52c6f5de18838237b5e))

## [0.7.9](https://github.com/defilantech/LLMKube/compare/v0.7.8...v0.7.9) (2026-05-18)


### Features

* add mlx-server runtime to the metal-agent ([#471](https://github.com/defilantech/LLMKube/issues/471)) ([8bf9808](https://github.com/defilantech/LLMKube/commit/8bf9808edc03f6d8485b21e390b9ad6fbad092df))
* add scale sub resource ([#474](https://github.com/defilantech/LLMKube/issues/474)) ([73419a5](https://github.com/defilantech/LLMKube/commit/73419a5efb6a2aee264a5787c1fa056d548e2137))


### Bug Fixes

* clear stale conditions when a model reaches Ready without a download ([#476](https://github.com/defilantech/LLMKube/issues/476)) ([06325b0](https://github.com/defilantech/LLMKube/commit/06325b0d72559b40625ef045840284903c897fac))
* inference PodMonitor selector matched no pods ([#481](https://github.com/defilantech/LLMKube/issues/481)) ([31ee4d6](https://github.com/defilantech/LLMKube/commit/31ee4d675016014306e7634935c04790dcfbd052))
* mark Metal local-path models Ready instead of stuck Copying ([#472](https://github.com/defilantech/LLMKube/issues/472)) ([c513c84](https://github.com/defilantech/LLMKube/commit/c513c84bd2a19253230b56e8d5bb11cca3778edd))
* metal-path InferenceService status and memory pre-flight ([#488](https://github.com/defilantech/LLMKube/issues/488)) ([98ef2c4](https://github.com/defilantech/LLMKube/commit/98ef2c4fb42e0d4aa248a8c77f6c09ae8c1058ac))
* point metal-agent mlx-server install hint at the Homebrew formula ([#477](https://github.com/defilantech/LLMKube/issues/477)) ([74b3333](https://github.com/defilantech/LLMKube/commit/74b33337f4abb5b54a1f1d9be216a4d5fc2e2c82))
* prevent concurrent runtime respawn in metal-agent ([#469](https://github.com/defilantech/LLMKube/issues/469)) ([f34640b](https://github.com/defilantech/LLMKube/commit/f34640b118e4a043888e2eb8bb20012c6f2d5b42))
* stop the operator fighting the HPA over Deployment replicas ([#485](https://github.com/defilantech/LLMKube/issues/485)) ([8fc70e2](https://github.com/defilantech/LLMKube/commit/8fc70e23cb6a8b699c7d853cf109d1e55561d6eb))


### Documentation

* add MAINTAINERS file and recommend private vulnerability reporting ([#479](https://github.com/defilantech/LLMKube/issues/479)) ([aaccb4d](https://github.com/defilantech/LLMKube/commit/aaccb4dea54b5cb52304b303b823a3531dfe5a4c))

## [0.7.8](https://github.com/defilantech/LLMKube/compare/v0.7.7...v0.7.8) (2026-05-14)


### Features

* configurable proxy + per-route/backend timeouts (closes [#457](https://github.com/defilantech/LLMKube/issues/457), [#458](https://github.com/defilantech/LLMKube/issues/458)) ([#461](https://github.com/defilantech/LLMKube/issues/461)) ([03d222a](https://github.com/defilantech/LLMKube/commit/03d222a759e5d639278ad554425efbd4bc1bac21))
* external provider URL defaults + cluster-wide LiteLLM URL (closes [#438](https://github.com/defilantech/LLMKube/issues/438)) ([#451](https://github.com/defilantech/LLMKube/issues/451)) ([26cd5ae](https://github.com/defilantech/LLMKube/commit/26cd5aebf517b006f9557a84051a13056ed88d82))
* Helm packaging, sample manifest, and concept doc for ModelRouter ([#448](https://github.com/defilantech/LLMKube/issues/448)) ([a513fdc](https://github.com/defilantech/LLMKube/commit/a513fdc44a66c741fd3c5bd4a464e80ebcc91338))
* ModelRouterReconciler skeleton with spec validation ([#445](https://github.com/defilantech/LLMKube/issues/445)) ([9b1a259](https://github.com/defilantech/LLMKube/commit/9b1a2597f6523c87f362c165626ea9a7512f2f15))
* reconcile router-proxy Deployment, Service, and ConfigMap ([#447](https://github.com/defilantech/LLMKube/issues/447)) ([856ecc3](https://github.com/defilantech/LLMKube/commit/856ecc3bae81f3038b287f29f78f51f0096e70e1))
* router-proxy binary with OpenAI streaming passthrough ([#446](https://github.com/defilantech/LLMKube/issues/446)) ([942d09a](https://github.com/defilantech/LLMKube/commit/942d09a6ab931dec8b92875610dc067622c3c5e6))
* router-proxy cluster e2e + runtime fail-closed 503 (closes [#430](https://github.com/defilantech/LLMKube/issues/430)) ([#450](https://github.com/defilantech/LLMKube/issues/450)) ([75151fa](https://github.com/defilantech/LLMKube/commit/75151fa1efcfb1b2e4febc47859245d8eaae033f))
* scaffold ModelRouter CRD types and deepcopy ([#442](https://github.com/defilantech/LLMKube/issues/442)) ([e6c60b3](https://github.com/defilantech/LLMKube/commit/e6c60b34bb0dd5167ff89fb9ae589168b7414d93))


### Bug Fixes

* close cloud-tier conns + drop local idle timeout (closes [#459](https://github.com/defilantech/LLMKube/issues/459)) ([#460](https://github.com/defilantech/LLMKube/issues/460)) ([173c26a](https://github.com/defilantech/LLMKube/commit/173c26a1c5663a0e8b4545a5a8cba7150e28e16e))
* don't quarantine backends on per-attempt context deadline (closes [#462](https://github.com/defilantech/LLMKube/issues/462)) ([#463](https://github.com/defilantech/LLMKube/issues/463)) ([80ef9c8](https://github.com/defilantech/LLMKube/commit/80ef9c81862ffb5e9e61594fffd12ee374f0d36a))
* **e2e:** unblock MicroShift SCC diagnostics + bump bootstrap timeout ([#466](https://github.com/defilantech/LLMKube/issues/466)) ([0c793b7](https://github.com/defilantech/LLMKube/commit/0c793b74b70a6f7baf1891f8e62cbbb59c3ff933))
* half-open circuit breaker on proxy + scale-to-zero status (closes [#452](https://github.com/defilantech/LLMKube/issues/452), [#453](https://github.com/defilantech/LLMKube/issues/453)) ([#454](https://github.com/defilantech/LLMKube/issues/454)) ([ac9302c](https://github.com/defilantech/LLMKube/commit/ac9302cb1b5ce90201276458aaf57b85b50cca2f))
* preserve external annotations on reconciler Deployment updates ([#468](https://github.com/defilantech/LLMKube/issues/468)) ([de580c1](https://github.com/defilantech/LLMKube/commit/de580c18f60e2239ee16027d77759ff7c729325d))


### Documentation

* add consumer-hardware model matrix guide ([#444](https://github.com/defilantech/LLMKube/issues/444)) ([dd07397](https://github.com/defilantech/LLMKube/commit/dd07397de39efd549581b5253ab2767bc442ba6c))
* **readme:** land ModelRouter prominently for the 0.7.8 release ([#464](https://github.com/defilantech/LLMKube/issues/464)) ([deb24bb](https://github.com/defilantech/LLMKube/commit/deb24bb572d85d40422e26c764a57f195642677a))
* **site:** air-gapped, OpenShift, macOS Metal guides + architecture refresh (Tier 1) ([#465](https://github.com/defilantech/LLMKube/issues/465)) ([5996a1e](https://github.com/defilantech/LLMKube/commit/5996a1e707df399070dcc67b3a6100b7c30cd8e5))
* **site:** drop stale "fifteen lines" claim in openshift-install Reference ([#467](https://github.com/defilantech/LLMKube/issues/467)) ([ec52ca8](https://github.com/defilantech/LLMKube/commit/ec52ca87da0644b839cb37d7a3db9cfbd1e5e4ac))

## [0.7.7](https://github.com/defilantech/LLMKube/compare/v0.7.6...v0.7.7) (2026-05-11)


### Features

* **agent:** vllm-swift runtime + TurboQuant passthrough ([#391](https://github.com/defilantech/LLMKube/issues/391)) ([#393](https://github.com/defilantech/LLMKube/issues/393)) ([2691e67](https://github.com/defilantech/LLMKube/commit/2691e67eb855e2af00b2767f046a34c1dfe07db7))
* **ci+chart:** make OpenShift a first-class deploy target (closes [#421](https://github.com/defilantech/LLMKube/issues/421)) ([#422](https://github.com/defilantech/LLMKube/issues/422)) ([798a13e](https://github.com/defilantech/LLMKube/commit/798a13e70d1b6a46e8dd08f448654fbed5f49de4))
* **crd:** add gpuMemoryUtilization and cpuOffloadGB to VLLMConfig ([#394](https://github.com/defilantech/LLMKube/issues/394)) ([6883f78](https://github.com/defilantech/LLMKube/commit/6883f784eae6813adb268ddb982b68d99faf45e7))
* **metal-agent:** emit Kubernetes events for memory-pressure transitions, evictions, skips, and respawn blocks (closes [#390](https://github.com/defilantech/LLMKube/issues/390)) ([#411](https://github.com/defilantech/LLMKube/issues/411)) ([e0d17d1](https://github.com/defilantech/LLMKube/commit/e0d17d1aa27246db1fda2d8bca4c90686d0fbc72))
* **observability:** runtime label on inference pods + recording rules + starter dashboard (refs [#409](https://github.com/defilantech/LLMKube/issues/409)) ([#410](https://github.com/defilantech/LLMKube/issues/410)) ([71743ed](https://github.com/defilantech/LLMKube/commit/71743ed7901d8f493a20583dea4c572d8d261304))


### Bug Fixes

* **controller:** default FSGroup to curl_group + Longhorn-backed e2e job (closes [#418](https://github.com/defilantech/LLMKube/issues/418), closes [#420](https://github.com/defilantech/LLMKube/issues/420)) ([adce90f](https://github.com/defilantech/LLMKube/commit/adce90fd46be37aa8ad6be566012b7c7dbd6d016))
* **controller:** stop hot-spinning on unreachable file:// model sources (closes [#405](https://github.com/defilantech/LLMKube/issues/405)) ([#412](https://github.com/defilantech/LLMKube/issues/412)) ([4ac6f57](https://github.com/defilantech/LLMKube/commit/4ac6f573910ea1f08aa41db2c3dbb374431a5490))


### Documentation

* add NVIDIA Blackwell B200 (sm_100) validation matrix (refs [#413](https://github.com/defilantech/LLMKube/issues/413)) ([#414](https://github.com/defilantech/LLMKube/issues/414)) ([bfda149](https://github.com/defilantech/LLMKube/commit/bfda149844c006d66acb5dcfc7c95909e2dfba8d))
* **operations:** seed runbooks index + first 2 entries (file:// hot-spin, metal-agent memory pressure) ([#417](https://github.com/defilantech/LLMKube/issues/417)) ([d3bce8d](https://github.com/defilantech/LLMKube/commit/d3bce8d7f1d481a5792135f5e46ffd5f77102334))
* port concepts/comparison to markdown (first Phase 1C content port) ([#403](https://github.com/defilantech/LLMKube/issues/403)) ([51c396b](https://github.com/defilantech/LLMKube/commit/51c396b9b0b66d2cabf985da4a3533347aefee76))
* **readme:** HN-launch readiness fixes (broken link, Apple Silicon CTA, quickstart memory) ([#401](https://github.com/defilantech/LLMKube/issues/401)) ([3e44bfb](https://github.com/defilantech/LLMKube/commit/3e44bfb8bcfb21ce950c3305b2ebca653645e191))
* refresh quickstart cast for v0.7.6 (HN launch) ([#404](https://github.com/defilantech/LLMKube/issues/404)) ([5abaddb](https://github.com/defilantech/LLMKube/commit/5abaddb99b994b393ac3201de4d363aba4d0f231))
* split docs/ into site/ and contributors/, prep for site rendering ([#396](https://github.com/defilantech/LLMKube/issues/396)) ([9299a31](https://github.com/defilantech/LLMKube/commit/9299a3168fef2f2afd1329a026f39486da42b8e6))
* **upgrade:** OpenShift / OKD / MicroShift installs must use `helm ... -f charts/llmkube/values-openshift.yaml` so restricted-v2 SCC can inject fsGroup from the namespace's allocated range ([adce90f](https://github.com/defilantech/LLMKube/commit/adce90fd46be37aa8ad6be566012b7c7dbd6d016))
* **upgrade:** operators using a custom `--init-container-image` whose user is not curl (uid=101 gid=102) should set `spec.podSecurityContext` on each InferenceService or pass `--default-fsgroup=<gid>` to the controller ([adce90f](https://github.com/defilantech/LLMKube/commit/adce90fd46be37aa8ad6be566012b7c7dbd6d016))
* **upgrade:** v0.7.7 rolls every InferenceService Pod once on first reconcile (Deployment template gains fsGroup=102 and the new `inference.llmkube.dev/runtime` label) ([adce90f](https://github.com/defilantech/LLMKube/commit/adce90fd46be37aa8ad6be566012b7c7dbd6d016))

## [0.7.6](https://github.com/defilantech/LLMKube/compare/v0.7.5...v0.7.6) (2026-05-03)


### Features

* **agent:** eviction safety floor + evictionProtection opt-out + late-spawn condition fix ([#186](https://github.com/defilantech/LLMKube/issues/186)) ([#384](https://github.com/defilantech/LLMKube/issues/384)) ([6544747](https://github.com/defilantech/LLMKube/commit/65447470c1fe4ca5291cb63eead12a3d9533de58))
* **agent:** memory-pressure eviction and respawn protection ([#186](https://github.com/defilantech/LLMKube/issues/186)) ([#382](https://github.com/defilantech/LLMKube/issues/382)) ([65a78b5](https://github.com/defilantech/LLMKube/commit/65a78b5409c1a98db8389516a7a8a2be3bc69dc2))
* **api:** add podAnnotations and podLabels passthrough (closes [#326](https://github.com/defilantech/LLMKube/issues/326)) ([#381](https://github.com/defilantech/LLMKube/issues/381)) ([baecd68](https://github.com/defilantech/LLMKube/commit/baecd687578f4fe240ce3d4a9d923908161fe10a))
* **api:** expose runtimeClassName on InferenceServiceSpec (closes [#375](https://github.com/defilantech/LLMKube/issues/375)) ([#380](https://github.com/defilantech/LLMKube/issues/380)) ([cc44ff5](https://github.com/defilantech/LLMKube/commit/cc44ff5e14ec0129cee411c5f704b28d15c6d38f))
* **crd:** add ParallelSlots support for vllm and fix llamacpp ([#340](https://github.com/defilantech/LLMKube/issues/340)) ([d81babb](https://github.com/defilantech/LLMKube/commit/d81babbc2b4ffb7437f6111e3b9e5e0c85ec66bc))


### Bug Fixes

* **catalog:** default phi-4-mini context to 8K (closes [#386](https://github.com/defilantech/LLMKube/issues/386)) ([#387](https://github.com/defilantech/LLMKube/issues/387)) ([7bcd685](https://github.com/defilantech/LLMKube/commit/7bcd6856837784c13f2534493ed059316f188db4))
* **controller:** drop model label from Deployment selector to make modelRef mutable (closes [#301](https://github.com/defilantech/LLMKube/issues/301)) ([#385](https://github.com/defilantech/LLMKube/issues/385)) ([a1de3bf](https://github.com/defilantech/LLMKube/commit/a1de3bf7801748666a0089bd44dbdc094a7e5244))
* derive metal InferenceService phase from Endpoints, not desiredReplicas (closes [#374](https://github.com/defilantech/LLMKube/issues/374)) ([#376](https://github.com/defilantech/LLMKube/issues/376)) ([350dafe](https://github.com/defilantech/LLMKube/commit/350dafe281d843527a53a10f4013a67b60d306cf))


### Documentation

* fix broken phi-3-mini command and dead benchmark link ([#369](https://github.com/defilantech/LLMKube/issues/369)) ([6a1fd58](https://github.com/defilantech/LLMKube/commit/6a1fd58b62966c3ee7c310c10859978bc75bf2df))
* HN launch prep README polish (llama.cpp credit, vLLM, KubeAI/llm-d) ([#371](https://github.com/defilantech/LLMKube/issues/371)) ([9d27774](https://github.com/defilantech/LLMKube/commit/9d277744d5fd3a59ea55888299f5c715e8e53523))

## [0.7.5](https://github.com/defilantech/LLMKube/compare/v0.7.4...v0.7.5) (2026-04-30)


### Bug Fixes

* **chart:** sync Helm CRDs from kubebuilder source and add CI guard ([#367](https://github.com/defilantech/LLMKube/issues/367)) ([73bd2b4](https://github.com/defilantech/LLMKube/commit/73bd2b40367a88c3f345fbcaf5872039505846d3))

## [0.7.4](https://github.com/defilantech/LLMKube/compare/v0.7.3...v0.7.4) (2026-04-29)


### Features

* **controller:** pin vLLM default image to v0.20.0 ([#362](https://github.com/defilantech/LLMKube/issues/362)) ([d2ae561](https://github.com/defilantech/LLMKube/commit/d2ae561bb4900a52e4e538cd10c19ca848d8e69b))


### Bug Fixes

* **controller:** defer HTTP(S) Model downloads to the workload init container ([#364](https://github.com/defilantech/LLMKube/issues/364)) ([469f542](https://github.com/defilantech/LLMKube/commit/469f5428d16a01a6f8f0797976f70e2f8ecba62b))

## [0.7.3](https://github.com/defilantech/LLMKube/compare/v0.7.2...v0.7.3) (2026-04-29)


### Features

* **agent:** cache-type-aware memory estimator + TurboQuant docs ([#355](https://github.com/defilantech/LLMKube/issues/355)) ([0697afd](https://github.com/defilantech/LLMKube/commit/0697afdc44939605bb76d0d0a8872c3d326ff934))
* **api:** add cacheTypeCustomK/V for non-enum llama.cpp KV cache types ([#351](https://github.com/defilantech/LLMKube/issues/351)) ([71bd762](https://github.com/defilantech/LLMKube/commit/71bd7622f983a1ea3a2b9032296346e094b753e1))
* **api:** add kvCacheCustomDtype for non-enum vLLM KV cache types ([#359](https://github.com/defilantech/LLMKube/issues/359)) ([5e796d0](https://github.com/defilantech/LLMKube/commit/5e796d0767e15a300dddd74819765c031aa5d7f4))


### Bug Fixes

* **agent:** respawn on InferenceService spec drift, honor replicas=0, and plumb full spec to llama-server flags ([#353](https://github.com/defilantech/LLMKube/issues/353)) ([ff54cad](https://github.com/defilantech/LLMKube/commit/ff54cad355096ce34d70aebf4fe114ab32745348))
* **controller:** use GGUF metadata name for downloaded model file basename ([#347](https://github.com/defilantech/LLMKube/issues/347)) ([e932c7a](https://github.com/defilantech/LLMKube/commit/e932c7ae1c484fab9f99202d9ea35a7c8abb3906))
* **vllm:** set enableServiceLinks=false on vLLM Pod spec ([#361](https://github.com/defilantech/LLMKube/issues/361)) ([01eb5c5](https://github.com/defilantech/LLMKube/commit/01eb5c5bcaf6740bc4054c5185cbcbdd17d2685f))
* **vllm:** use positional model argument instead of deprecated --model ([#360](https://github.com/defilantech/LLMKube/issues/360)) ([a17566c](https://github.com/defilantech/LLMKube/commit/a17566cc5211c2f2dea1a22dbe40c74031c486fa))

## [0.7.2](https://github.com/defilantech/LLMKube/compare/v0.7.1...v0.7.2) (2026-04-27)


### Features

* **agent:** expose Apple Silicon power gauges via powermetrics ([#334](https://github.com/defilantech/LLMKube/issues/334)) ([58a94a7](https://github.com/defilantech/LLMKube/commit/58a94a7729daf95162e3feca347b86e2119e51b5))
* **make:** one-command install-powermetrics-sudo + uninstall targets ([#336](https://github.com/defilantech/LLMKube/issues/336)) ([af48077](https://github.com/defilantech/LLMKube/commit/af4807795c605e97e532e2df38aec9566b8a1d25))


### Bug Fixes

* **agent:** make executor startup timeouts configurable; raise defaults to 120s ([#330](https://github.com/defilantech/LLMKube/issues/330)) ([5aa5fa2](https://github.com/defilantech/LLMKube/commit/5aa5fa2f5063bd14ff4396efec6ce93005dd8f5d))
* **agent:** reconcile orphaned Service+Endpoints on agent startup ([#332](https://github.com/defilantech/LLMKube/issues/332)) ([d88c541](https://github.com/defilantech/LLMKube/commit/d88c541e28badb179723dcb2c907646d2e833c49))

## [0.7.1](https://github.com/defilantech/LLMKube/compare/v0.7.0...v0.7.1) (2026-04-25)


### Features

* **agent:** pass Apple Silicon-optimized flags to llama-server ([#327](https://github.com/defilantech/LLMKube/issues/327)) ([a69ab6a](https://github.com/defilantech/LLMKube/commit/a69ab6a32c1039af53a2afcc8a8792e4932753eb))
* **chart:** add values.schema.json for Helm value validation ([#322](https://github.com/defilantech/LLMKube/issues/322)) ([1f8a34d](https://github.com/defilantech/LLMKube/commit/1f8a34d86077d0afb015db3d1567f7bd75f98bda))
* **crd:** extend InferenceService vLLM config for agentic-coding flags ([#306](https://github.com/defilantech/LLMKube/issues/306)) ([cb2aa6a](https://github.com/defilantech/LLMKube/commit/cb2aa6a8c8c921e3db11c71f9309b5b38dafb2df))
* **security:** supply-chain MVP — checksum install, govulncheck, gosec, codecov ([#310](https://github.com/defilantech/LLMKube/issues/310)) ([f17f59d](https://github.com/defilantech/LLMKube/commit/f17f59d7f3be20d9719591f0d70f9102968e8365))


### Bug Fixes

* **agent:** detect stalled K8s polling and exit for supervisor restart ([#328](https://github.com/defilantech/LLMKube/issues/328)) ([c0636cc](https://github.com/defilantech/LLMKube/commit/c0636cc7ede733f43c6d38c99c615fe4c1d73659))
* **agent:** let the kernel pick free ports for llama-server ([#321](https://github.com/defilantech/LLMKube/issues/321)) ([8111395](https://github.com/defilantech/LLMKube/commit/8111395c60f8f005082ace9efd7eb57b7f2b92d6))
* bump InferenceService spec.contextSize cap from 131072 to 2097152 ([#300](https://github.com/defilantech/LLMKube/issues/300)) ([a46a1bf](https://github.com/defilantech/LLMKube/commit/a46a1bf31ba222f66a7474d580500fe029640294))


### Documentation

* add ADOPTERS.md inviting public user listings ([#324](https://github.com/defilantech/LLMKube/issues/324)) ([871a0cb](https://github.com/defilantech/LLMKube/commit/871a0cb8b5eba4e1fb918dfab2c2d67938ad73c7))
* backfill ⚠ BREAKING CHANGES section into 0.7.0 changelog ([#296](https://github.com/defilantech/LLMKube/issues/296)) ([2ad4640](https://github.com/defilantech/LLMKube/commit/2ad4640c56b7592a5b3e7f337ec72444389012c9))

## [0.7.0](https://github.com/defilantech/LLMKube/compare/v0.6.0...v0.7.0) (2026-04-18)


### ⚠ BREAKING CHANGES

* **sharding:** `sharding.strategy: tensor` on a Model now correctly maps to llama.cpp's `--split-mode row` instead of silently falling back to `--split-mode layer`. Configs that set `strategy: tensor` expecting layer behavior may see performance regressions or new failure modes under concurrent load (particularly on consumer PCIe multi-GPU setups with quantized models). Explicitly set `strategy: layer` to retain the previous behavior. ([#291](https://github.com/defilantech/LLMKube/issues/291))
* **vllm:** InferenceService `spec.extraArgs` is now forwarded to the vLLM runtime. Previously `extraArgs` was silently ignored when `runtime: vllm`. Configs that placed llama.cpp-only flags in `extraArgs` on a vLLM InferenceService will start failing at pod startup. Audit any vLLM InferenceService that sets `extraArgs` before upgrading. ([#291](https://github.com/defilantech/LLMKube/issues/291))


### Features

* add hybrid GPU/CPU offloading support for MoE models ([#281](https://github.com/defilantech/LLMKube/issues/281)) ([2287f66](https://github.com/defilantech/LLMKube/commit/2287f664a638fc1a3e976ef63b902eb951adefa9))
* add tensor overrides and batch size controls for hybrid offloading ([#283](https://github.com/defilantech/LLMKube/issues/283)) ([8be4adc](https://github.com/defilantech/LLMKube/commit/8be4adc56bfb959049ae84a3da48cc4f8ab7d98e))
* expose additional runtime controls for llama.cpp and vllm ([#291](https://github.com/defilantech/LLMKube/issues/291)) ([2245718](https://github.com/defilantech/LLMKube/commit/2245718ae7790f399f96eb66e28717af3d593d97))
* recognize runtime-resolved sources (HF repo IDs) in Model controller ([#293](https://github.com/defilantech/LLMKube/issues/293)) ([953e8a7](https://github.com/defilantech/LLMKube/commit/953e8a7de00836cc82173de4b81e06a406d43772))


### Bug Fixes

* inherit runAsUser/runAsGroup from podSecurityContext  ([#274](https://github.com/defilantech/LLMKube/issues/274)) ([72b9b5c](https://github.com/defilantech/LLMKube/commit/72b9b5cb6260e918bc56bef0c0bf137d69216b85))


### Documentation

* surface breaking behavior changes for 0.7.0 ([#294](https://github.com/defilantech/LLMKube/issues/294)) ([e234a40](https://github.com/defilantech/LLMKube/commit/e234a400ca3a20cf43d6d29dbb9f7e361b577a00))

## [0.6.0](https://github.com/defilantech/LLMKube/compare/v0.5.3...v0.6.0) (2026-04-08)


### ⚠ BREAKING CHANGES

* update default CUDA image to server-cuda13 for Qwen3.5 and Blackwell support ([#262](https://github.com/defilantech/LLMKube/issues/262))

### Features

* add first-class PersonaPlex (Moshi) runtime backend ([#272](https://github.com/defilantech/LLMKube/issues/272)) ([2b1c948](https://github.com/defilantech/LLMKube/commit/2b1c948052806108ea2dea3debeea54379dc450b))
* add Grafana inference metrics dashboard ([#269](https://github.com/defilantech/LLMKube/issues/269)) ([be376c6](https://github.com/defilantech/LLMKube/commit/be376c67523cd2565997bd0cae886d19c2bc51ee))
* add HPA autoscaling for InferenceService ([#260](https://github.com/defilantech/LLMKube/issues/260)) ([2d16502](https://github.com/defilantech/LLMKube/commit/2d165023b3595a137104acff382474ee5498c5ba))
* add pluggable runtime backends for non-llama.cpp inference engines ([#271](https://github.com/defilantech/LLMKube/issues/271)) ([bb1576c](https://github.com/defilantech/LLMKube/commit/bb1576c04f685b5657aef7b0fb3f2c9a840fcd1a))
* add vLLM and TGI runtime backends with per-runtime HPA metrics ([#273](https://github.com/defilantech/LLMKube/issues/273)) ([441c7c7](https://github.com/defilantech/LLMKube/commit/441c7c77cf72936fd1cf31ea0b44914018579172))
* separate image registry from repository in Helm chart ([#268](https://github.com/defilantech/LLMKube/issues/268)) ([5c059a4](https://github.com/defilantech/LLMKube/commit/5c059a4f2b26227684c8e148793e259c05e82daa))
* support custom layer splits from GPUShardingSpec ([#267](https://github.com/defilantech/LLMKube/issues/267)) ([a37701c](https://github.com/defilantech/LLMKube/commit/a37701c0bd355b0e209650e8b52a243b61efcdc5))
* update default CUDA image to server-cuda13 for Qwen3.5 and Blackwell support ([#262](https://github.com/defilantech/LLMKube/issues/262)) ([cc9a95e](https://github.com/defilantech/LLMKube/commit/cc9a95eadd5077c6234f2cbf0518a804a303269a))

## [0.5.3](https://github.com/defilantech/LLMKube/compare/v0.5.2...v0.5.3) (2026-04-01)


### Features

* add KV cache type configuration and extraArgs escape hatch ([#256](https://github.com/defilantech/LLMKube/issues/256)) ([7a4b855](https://github.com/defilantech/LLMKube/commit/7a4b855d180cabd224b5121eff60298c3bfb24f2))
* add Ollama as runtime backend for Metal agent ([#258](https://github.com/defilantech/LLMKube/issues/258)) ([6148b89](https://github.com/defilantech/LLMKube/commit/6148b899547966bc18719bf73243af873d9064c4))
* add oMLX as alternative runtime backend for Metal agent ([#257](https://github.com/defilantech/LLMKube/issues/257)) ([eaf9045](https://github.com/defilantech/LLMKube/commit/eaf90451c9f15cdd02f6eafbef12eda81768b955))


### Bug Fixes

* improve Metal agent usability ([#254](https://github.com/defilantech/LLMKube/issues/254)) ([149c582](https://github.com/defilantech/LLMKube/commit/149c582305b32b9bd51f498d7e2a85aa0dead223))

## [0.5.2](https://github.com/defilantech/LLMKube/compare/v0.5.1...v0.5.2) (2026-03-27)


### Features

* add pod security context defaults and CRD overrides ([#239](https://github.com/defilantech/LLMKube/issues/239)) ([904432b](https://github.com/defilantech/LLMKube/commit/904432b4e4669d9a2efb44de43f2c49c4747d9b5))


### Documentation

* add CNCF/Kubernetes trademark disclaimer ([#246](https://github.com/defilantech/LLMKube/issues/246)) ([27a49eb](https://github.com/defilantech/LLMKube/commit/27a49eb46e37d53c028a53e46526ef9f408c9b7e))
* add Discord community link ([#236](https://github.com/defilantech/LLMKube/issues/236)) ([c0d499d](https://github.com/defilantech/LLMKube/commit/c0d499d0bf5cbac220851ec5da81a04d466d2bdc))
* add OpenShift troubleshooting to README ([#241](https://github.com/defilantech/LLMKube/issues/241)) ([47fd1b0](https://github.com/defilantech/LLMKube/commit/47fd1b039e64192e459ba50fc76f4d05293eabd8))

## [0.5.1](https://github.com/defilantech/LLMKube/compare/v0.5.0...v0.5.1) (2026-03-16)


### Features

* add memory pressure watchdog with runtime monitoring ([#216](https://github.com/defilantech/LLMKube/issues/216)) ([5fa6d54](https://github.com/defilantech/LLMKube/commit/5fa6d54f778e68f9bf4739fb232e05c9a9791971))
* add pvc:// model source and SHA256 integrity verification ([#229](https://github.com/defilantech/LLMKube/issues/229)) ([1b94f5d](https://github.com/defilantech/LLMKube/commit/1b94f5d560dd596315af76a40f377d6b8f34cedf))
* auto-detect llama-server from Homebrew paths on macOS ([#215](https://github.com/defilantech/LLMKube/issues/215)) ([a1e4302](https://github.com/defilantech/LLMKube/commit/a1e4302702e6531f2a6cbda9434d9613514cf15a))


### Bug Fixes

* controller metrics port declarations and ServiceMonitor consistency ([#214](https://github.com/defilantech/LLMKube/issues/214)) ([296ec99](https://github.com/defilantech/LLMKube/commit/296ec990c17484a823a6b4261ce409b894535e02))
* correct CHANGELOG entry from 0.4.21 to 0.5.0 ([#212](https://github.com/defilantech/LLMKube/issues/212)) ([f7f703a](https://github.com/defilantech/LLMKube/commit/f7f703ad32404a2a38aeab428ed76c37b0a8fcf8))
* quote job-level if expression to fix YAML parsing in helm-chart workflow ([8714b9f](https://github.com/defilantech/LLMKube/commit/8714b9fc60d7020be4c21d5764ced7b88bd7f97a))

## [0.5.0](https://github.com/defilantech/LLMKube/compare/v0.4.20...v0.5.0) (2026-03-04)


### Features

* add pre-flight memory validation for Metal agent ([#204](https://github.com/defilantech/LLMKube/issues/204)) ([ba252ef](https://github.com/defilantech/LLMKube/commit/ba252efc6bf6cfbf6f29866a249cd6543e03dfed))
* add health checks, metrics, and continuous monitoring to Metal agent ([#205](https://github.com/defilantech/LLMKube/issues/205)) ([a113fd1](https://github.com/defilantech/LLMKube/commit/a113fd1b5a8eb04608adbab719dee03c11d2fa54))
* add per-model memoryBudget and memoryFraction CRD fields ([#206](https://github.com/defilantech/LLMKube/issues/206)) ([e632369](https://github.com/defilantech/LLMKube/commit/e6323692ae35ea2e9bcd07abbc074b4393da2875))


### Bug Fixes

* **agent:** unregister service endpoints on metal process delete ([#168](https://github.com/defilantech/LLMKube/issues/168)) ([147b9bc](https://github.com/defilantech/LLMKube/commit/147b9bcb7a8ece1ecb2a91c62a249c591f9c9a07))
* enable controller metrics endpoint in Helm chart ([#195](https://github.com/defilantech/LLMKube/issues/195)) ([70940af](https://github.com/defilantech/LLMKube/commit/70940afc948dae5a1a6d1fc6d4e330908ec973dc))
* prevent model re-download of cached models after helm upgrade ([#203](https://github.com/defilantech/LLMKube/issues/203)) ([a8f9a88](https://github.com/defilantech/LLMKube/commit/a8f9a886f0e9d081505183f1d30d2a37ee050068))
* use Recreate strategy for GPU workloads to prevent rolling update deadlock ([#196](https://github.com/defilantech/LLMKube/issues/196)) ([2e45181](https://github.com/defilantech/LLMKube/commit/2e4518106cd9306b4d2a472fc9c9432d015a69c9))


### Documentation

* rewrite README for clarity, positioning, and growth ([#190](https://github.com/defilantech/LLMKube/issues/190)) ([a7fc152](https://github.com/defilantech/LLMKube/commit/a7fc15238fe5c3dfe698aa6acb05234fe8b51adc))

## [0.4.20](https://github.com/defilantech/LLMKube/compare/v0.4.19...v0.4.20) (2026-02-28)


### Features

* add license compliance scanning for GGUF models ([#188](https://github.com/defilantech/LLMKube/issues/188)) ([c26400a](https://github.com/defilantech/LLMKube/commit/c26400a319af79995dc7bd5b20843b9926f0cfb4))
* add Prometheus metrics, OpenTelemetry tracing, and inference observability ([#189](https://github.com/defilantech/LLMKube/issues/189)) ([c653ff1](https://github.com/defilantech/LLMKube/commit/c653ff1c2f1dbbe564a56cee22f34efc2d463049))
* add PVC inspection to cache list for orphaned entry detection ([#183](https://github.com/defilantech/LLMKube/issues/183)) ([2723d92](https://github.com/defilantech/LLMKube/commit/2723d92b7030472f8dd0ba57f5dd523356672d94))
* **agent:** add structured zap logging to metal agent ([#164](https://github.com/defilantech/LLMKube/issues/164)) ([e9d143c](https://github.com/defilantech/LLMKube/commit/e9d143c25e61438642ca2a033c3daaaf7e3a93d6))
* **deps:** upgrade to Kubernetes 1.35 and controller-runtime v0.23.1 ([#175](https://github.com/defilantech/LLMKube/issues/175)) ([3c323f4](https://github.com/defilantech/LLMKube/commit/3c323f46ecfb3ec1b1d4849ce4b9c710d7cc8658))


### Bug Fixes

* correct Metal quickstart docs for selectorless services ([#173](https://github.com/defilantech/LLMKube/issues/173)) ([89471ec](https://github.com/defilantech/LLMKube/commit/89471ec7f5569ca0192fb76c15bd408aa2986c1b))
* prevent command injection in init container shell commands ([#172](https://github.com/defilantech/LLMKube/issues/172)) ([3aa9cc3](https://github.com/defilantech/LLMKube/commit/3aa9cc30fce879f49ff42389fda5633c00d6396a))
* remove mutable latest tags and pin container images ([#174](https://github.com/defilantech/LLMKube/issues/174)) ([3c4569a](https://github.com/defilantech/LLMKube/commit/3c4569aafdb73127eeee2260e8d722459a91823a))


### Documentation

* add Apple Silicon Metal option to bug report template ([#169](https://github.com/defilantech/LLMKube/issues/169)) ([e7689d8](https://github.com/defilantech/LLMKube/commit/e7689d868f2034f4e60d37a813cb4c72bf2b3f37))

## [0.4.19](https://github.com/defilantech/LLMKube/compare/v0.4.18...v0.4.19) (2026-02-21)


### Features

* add --jinja flag for tool/function calling support ([#162](https://github.com/defilantech/LLMKube/issues/162)) ([47624ca](https://github.com/defilantech/LLMKube/commit/47624ca2e060aa0e1accd9950f3b15cd66312f46))

## [0.4.18](https://github.com/defilantech/LLMKube/compare/v0.4.17...v0.4.18) (2026-02-20)


### Bug Fixes

* **agent:** read contextSize from InferenceService CRD ([#160](https://github.com/defilantech/LLMKube/issues/160)) ([17f58d4](https://github.com/defilantech/LLMKube/commit/17f58d40c20c83d1cbb1d19e2ec473c18af7b218))


### Documentation

* update README and Metal Agent guide for remote K8s architecture ([#156](https://github.com/defilantech/LLMKube/issues/156)) ([79145b2](https://github.com/defilantech/LLMKube/commit/79145b2b2b59137d7792e0d1c3c36c1b78b9b460))

## [0.4.17](https://github.com/defilantech/LLMKube/compare/v0.4.16...v0.4.17) (2026-02-20)


### Bug Fixes

* **agent:** filter InferenceServices by Metal accelerator type ([#157](https://github.com/defilantech/LLMKube/issues/157)) ([5737bb7](https://github.com/defilantech/LLMKube/commit/5737bb7c1cc9510507f9fda91519ecbfd1ab3271))

## [0.4.16](https://github.com/defilantech/LLMKube/compare/v0.4.15...v0.4.16) (2026-02-20)


### Features

* **agent:** add --host-ip flag for remote K8s cluster support ([#155](https://github.com/defilantech/LLMKube/issues/155)) ([b425569](https://github.com/defilantech/LLMKube/commit/b42556919afe0089e6ebde1d35fe79459e116fcb))


### Documentation

* Add Metal Agent (Apple Silicon) support to README ([#151](https://github.com/defilantech/LLMKube/issues/151)) ([3579426](https://github.com/defilantech/LLMKube/commit/3579426ea24616f75104233f90fdb0b90b933070))

## [0.4.15](https://github.com/defilantech/LLMKube/compare/v0.4.14...v0.4.15) (2026-02-15)


### Bug Fixes

* **inference:** pass value to --flash-attn for newer llama.cpp versions ([#148](https://github.com/defilantech/LLMKube/issues/148)) ([25e08d0](https://github.com/defilantech/LLMKube/commit/25e08d0270241d15c0a1815c11e12627cfe5eb27))

## [0.4.14](https://github.com/defilantech/LLMKube/compare/v0.4.13...v0.4.14) (2026-02-15)


### Features

* **gguf:** add native Go GGUF parser with CRD integration and CLI inspect ([#140](https://github.com/defilantech/LLMKube/issues/140)) ([9d96ed4](https://github.com/defilantech/LLMKube/commit/9d96ed4b7e0409d14808f536b23f615b7e232004))
* **inference:** add flashAttention and contextSize to sample manifest ([914c929](https://github.com/defilantech/LLMKube/commit/914c929e0ae180bc7c1219582fc97e85398e47fe)), closes [#145](https://github.com/defilantech/LLMKube/issues/145)

## [0.4.13](https://github.com/defilantech/LLMKube/compare/v0.4.12...v0.4.13) (2026-02-07)


### Features

* **controller:** make init container image configurable ([#128](https://github.com/defilantech/LLMKube/issues/128)) ([38ccdf0](https://github.com/defilantech/LLMKube/commit/38ccdf0a1075373ce4b3e40d42ed6fe8e558f1ba))
* expose llama.cpp parallel slots in InferenceService CRD ([#133](https://github.com/defilantech/LLMKube/issues/133)) ([cae7b52](https://github.com/defilantech/LLMKube/commit/cae7b52d780bff34ce1a6c1cf86165859e171621))
* **helm:** add optional NetworkPolicy for controller manager ([#135](https://github.com/defilantech/LLMKube/issues/135)) ([8d61ce3](https://github.com/defilantech/LLMKube/commit/8d61ce3811a0d79be136ed078388a39310ad4f3a))
* update model catalog with DeepSeek R1 and refresh stale entries ([#131](https://github.com/defilantech/LLMKube/issues/131)) ([89eb5a6](https://github.com/defilantech/LLMKube/commit/89eb5a6e99b27f8dbc4847727bc0d72834919a70))

## [0.4.12](https://github.com/defilantech/LLMKube/compare/v0.4.11...v0.4.12) (2026-01-22)


### Features

* add custom CA support and fix deprecated image tags ([#124](https://github.com/defilantech/LLMKube/issues/124)) ([5ec912e](https://github.com/defilantech/LLMKube/commit/5ec912e1c80076cd9a7af0c9e9ad98fe92381a27))

## [0.4.11](https://github.com/defilantech/LLMKube/compare/v0.4.10...v0.4.11) (2026-01-22)


### Bug Fixes

* **cli:** use numeric comparison for version checking ([#109](https://github.com/defilantech/LLMKube/issues/109)) ([05e0025](https://github.com/defilantech/LLMKube/commit/05e00250b9be4e115e7be78bef84e08bd2d1d1b4))
* **controller:** use fully qualified image names for curl ([#121](https://github.com/defilantech/LLMKube/issues/121)) ([213660b](https://github.com/defilantech/LLMKube/commit/213660b031c6ea19d9abe5eeaab5de3abb5aebc8))

## [0.4.10](https://github.com/defilantech/LLMKube/compare/v0.4.9...v0.4.10) (2025-12-07)


### Features

* add 32B models to catalog with --context flag ([#88](https://github.com/defilantech/LLMKube/issues/88)) ([6c06602](https://github.com/defilantech/LLMKube/commit/6c066026b11c108072fab77c2d7b6ee61b432203))
* add air-gapped deployment support for local model paths ([#85](https://github.com/defilantech/LLMKube/issues/85)) ([31fe8d0](https://github.com/defilantech/LLMKube/commit/31fe8d051fa5be51626dc64c4bc56d05dbfade7a))
* add GPU observability config and Grafana dashboard ([#105](https://github.com/defilantech/LLMKube/issues/105)) ([571643f](https://github.com/defilantech/LLMKube/commit/571643fadcc6a106f360b8bd1ceec26360f62058))
* **cli:** add comprehensive benchmark test suites and sweeps ([#107](https://github.com/defilantech/LLMKube/issues/107)) ([323a28a](https://github.com/defilantech/LLMKube/commit/323a28ad8c1412fd1a09cd7e18cf7b42d7b55de8))
* **cli:** add stress testing mode to benchmark command ([#104](https://github.com/defilantech/LLMKube/issues/104)) ([530c82e](https://github.com/defilantech/LLMKube/commit/530c82e1f0c62b56a7accae9026ef8a6df7ce1cd))


### Documentation

* add community standards and security policy ([#92](https://github.com/defilantech/LLMKube/issues/92)) ([e7c9cad](https://github.com/defilantech/LLMKube/commit/e7c9cad0887cbe43bcc72c01500919b9268009a2))
* update documentation for v0.4.9 GPU scheduling features ([#83](https://github.com/defilantech/LLMKube/issues/83)) ([0934e8f](https://github.com/defilantech/LLMKube/commit/0934e8f605b3d65eee74fd2e62e8eeb3132f4518))

## [0.4.9](https://github.com/defilantech/LLMKube/compare/v0.4.8...v0.4.9) (2025-12-01)


### Features

* add GPU contention visibility, queue position, and priority classes ([#81](https://github.com/defilantech/LLMKube/issues/81)) ([c0220e5](https://github.com/defilantech/LLMKube/commit/c0220e5a392a5958d826eabdffe68bfce46f84d4))


### Documentation

* add getting started video to README ([#76](https://github.com/defilantech/LLMKube/issues/76)) ([ceb83d7](https://github.com/defilantech/LLMKube/commit/ceb83d79d4338eafcedb6cce583321bb6100bc7e))

## [0.4.8](https://github.com/defilantech/LLMKube/compare/v0.4.7...v0.4.8) (2025-11-27)


### Features

* Support configurable context size for llama.cpp server ([#73](https://github.com/defilantech/LLMKube/issues/73)) ([6f8e04b](https://github.com/defilantech/LLMKube/commit/6f8e04bc9c420772e65a5dffe1961ae9e92144a4))

## [0.4.7](https://github.com/defilantech/LLMKube/compare/v0.4.6...v0.4.7) (2025-11-26)


### Bug Fixes

* Don't mark Helm chart release as latest ([#70](https://github.com/defilantech/LLMKube/issues/70)) ([761b154](https://github.com/defilantech/LLMKube/commit/761b154a7f51fa38727c70f82dd8020b59807289))

## [0.4.6](https://github.com/defilantech/LLMKube/compare/v0.4.5...v0.4.6) (2025-11-26)


### Bug Fixes

* Set empty component to prevent llmkube- prefix in releases ([#68](https://github.com/defilantech/LLMKube/issues/68)) ([45b61c6](https://github.com/defilantech/LLMKube/commit/45b61c680e4880040f9cab36fbf28cb931686462))

## [0.4.5](https://github.com/defilantech/LLMKube/compare/v0.4.4...v0.4.5) (2025-11-26)


### Bug Fixes

* Clean up release process - single release with proper notes ([#66](https://github.com/defilantech/LLMKube/issues/66)) ([4deae85](https://github.com/defilantech/LLMKube/commit/4deae853cacc3aae86b5782c3e2ee79e18011f7e))

## [0.4.4](https://github.com/defilantech/LLMKube/compare/v0.4.3...v0.4.4) (2025-11-26)


### Bug Fixes

* Trigger GoReleaser and Helm release from Release Please workflow ([#64](https://github.com/defilantech/LLMKube/issues/64)) ([9a37a77](https://github.com/defilantech/LLMKube/commit/9a37a77e556d6f811cb6a090125a4a73e2e9c346))

## [0.4.3](https://github.com/defilantech/LLMKube/compare/v0.4.2...v0.4.3) (2025-11-26)


### Features

* Add benchmark command and reorganize documentation ([58307be](https://github.com/defilantech/LLMKube/commit/58307bece720644bbdf1e27026a90279b9009c51))
* Add benchmark command and reorganize documentation ([ac8888e](https://github.com/defilantech/LLMKube/commit/ac8888ea2ac41f90ebd6b529deea86b2fa67f24f)), closes [#6](https://github.com/defilantech/LLMKube/issues/6)
* Add Helm chart for easy installation ([5718804](https://github.com/defilantech/LLMKube/commit/5718804a33905a30393993156c8c0ec4a56d0538))
* Add Helm chart for easy installation with comprehensive CI testing ([3ea3bfd](https://github.com/defilantech/LLMKube/commit/3ea3bfd27ce864f7884f25ae9db65ed52eb68e01)), closes [#9](https://github.com/defilantech/LLMKube/issues/9)
* Add Metal GPU support for macOS (Apple Silicon) ([f673c26](https://github.com/defilantech/LLMKube/commit/f673c26bd4ac1a285dc7e72ffe6a930bc586b855)), closes [#33](https://github.com/defilantech/LLMKube/issues/33)
* Add model catalog with 10 pre-configured models ([404d722](https://github.com/defilantech/LLMKube/commit/404d722e70d3e885f1e437ebdadf38fe43c7689a))
* Add model catalog with 10 pre-configured models (Phase 1) ([0fd969a](https://github.com/defilantech/LLMKube/commit/0fd969a8268d47045f18771206036cc5d243ba3e))
* Add persistent model cache to avoid re-downloading ([83f844f](https://github.com/defilantech/LLMKube/commit/83f844f7b8ca18c2eed407b0f6995f2dc13e0965)), closes [#52](https://github.com/defilantech/LLMKube/issues/52)
* Add Release Please automation and version-agnostic docs ([dc2d54e](https://github.com/defilantech/LLMKube/commit/dc2d54ea15f936a62b6fa1d382c1f606d97a5610))
* **helm:** Add image digest support for production deployments ([a38801d](https://github.com/defilantech/LLMKube/commit/a38801dd61d5f6606209577744cc5376bf1eb626))
* Implement automatic port forwarding for benchmark command ([472b3ae](https://github.com/defilantech/LLMKube/commit/472b3ae74b73d1d55d5a8a2051625ed1c3834ad9))
* Multi-GPU support with layer-based sharding ([#47](https://github.com/defilantech/LLMKube/issues/47)) ([4797609](https://github.com/defilantech/LLMKube/commit/479760973eb811a0b7a71c711f52ca3d8695b761))
* Persistent model cache with per-namespace PVC support ([ab04261](https://github.com/defilantech/LLMKube/commit/ab0426161e3765e539e82ccbf864da943974f199))
* Set up Helm repository on GitHub Pages ([8d62737](https://github.com/defilantech/LLMKube/commit/8d62737931093e429b832f6f862457056fb80cb4))
* Support per-namespace model cache PVCs ([c3cb891](https://github.com/defilantech/LLMKube/commit/c3cb891dc74c3718f495068c98418d84c78b6da9))


### Bug Fixes

* Add cacheKey to CRD and restrict cache to llmkube-system namespace ([464c23d](https://github.com/defilantech/LLMKube/commit/464c23d07bffebcab8cda58d8ce8d00ad8d4ecba))
* Add CRD keep policy and improve security test reliability ([ff32296](https://github.com/defilantech/LLMKube/commit/ff32296a45174bdce6070844a68007e2c45cf3fe))
* Add Helm chart publishing to release workflow ([8baf9c4](https://github.com/defilantech/LLMKube/commit/8baf9c4b09ea27f8b229adb499582f83eff2e5be))
* Add Helm chart publishing to release workflow ([03bab72](https://github.com/defilantech/LLMKube/commit/03bab72a74496085b79e3c51838f9853ed674062))
* Add Homebrew archive IDs and v0.3.0 release notes ([cea933b](https://github.com/defilantech/LLMKube/commit/cea933beac2607122772d14184b35da04738b7f9))
* Address lint issues in benchmark command ([bf80610](https://github.com/defilantech/LLMKube/commit/bf806107c664425d9f8a4a3056600ba6ec95b34e))
* Address linter errors in catalog implementation ([8932e4f](https://github.com/defilantech/LLMKube/commit/8932e4fbb3fe8d1fea1fedba5bb18f3cd02808c8))
* Address linter issues in Metal agent code ([3f1f678](https://github.com/defilantech/LLMKube/commit/3f1f678502c985b04d48a1c8c8bc44ea68d8a542))
* **controller:** Add Model watch to InferenceService controller ([cb4e201](https://github.com/defilantech/LLMKube/commit/cb4e2019583a811fa98af1a446bd0df6b6c3cba2))
* Correct CLI binary path in E2E tests ([41af555](https://github.com/defilantech/LLMKube/commit/41af55589ba6b17f07119b50d96db9c39eac6ea3))
* Fix GoReleaser Homebrew tap configuration for v0.3.0 ([4e95c04](https://github.com/defilantech/LLMKube/commit/4e95c04718b83acf59fb4401bbb9c897e34b4a5c))
* Further increase Helm CI timeout and readiness probe delay ([5453d66](https://github.com/defilantech/LLMKube/commit/5453d66a21be60af17528724c4c760b7524c358f))
* Further increase Helm CI timeout and readiness probe delay ([fd577d3](https://github.com/defilantech/LLMKube/commit/fd577d3137da086346524f1802e47219feefa1fa))
* Handle resp.Body.Close error in version check (linter) ([fb3adf5](https://github.com/defilantech/LLMKube/commit/fb3adf57913744e08ebffb58af6877bd15fbeb93))
* Increase Helm chart CI timeout from 2m to 5m ([7a08b45](https://github.com/defilantech/LLMKube/commit/7a08b45a3f96fa85ec71f609d8c035c4a3e91db9))
* Increase Helm chart CI timeout from 2m to 5m ([ced2210](https://github.com/defilantech/LLMKube/commit/ced2210ea28d453fdac4c7346bc98f66684893b1))
* InferenceService stuck in Pending when Model becomes Ready ([4d20aec](https://github.com/defilantech/LLMKube/commit/4d20aec51760ed5fa6946a1be57045eee4b84593))
* Metal agent production fixes and testing improvements ([8744c7b](https://github.com/defilantech/LLMKube/commit/8744c7b54e23cbb77609a97340d9be9dd5da931c))
* Resolve Helm chart CI test failures ([9919696](https://github.com/defilantech/LLMKube/commit/99196961bf91e4c285182211a7a6fdec574ae7e7))
* Resolve staticcheck SA5011 lint errors and update CONTRIBUTING.md ([#60](https://github.com/defilantech/LLMKube/issues/60)) ([c0b5824](https://github.com/defilantech/LLMKube/commit/c0b5824fa3c42a547c1c760c7dbb5dd68bd4e89f))
* Sanitize Service names for DNS-1035 compliance (v0.3.3) ([db81990](https://github.com/defilantech/LLMKube/commit/db819902a121628c196899b9b449eeccf3be9394))
* Sanitize Service names to comply with DNS-1035 requirements ([b431986](https://github.com/defilantech/LLMKube/commit/b431986ceae6b383ee064bec595c922a42394a8e))
* Skip containerized Deployment for Metal accelerator and add version check ([d300e64](https://github.com/defilantech/LLMKube/commit/d300e64efb57a10917018c000d9d855d51d9dcc6))
* Skip containerized Deployment for Metal accelerator and add version check ([8dab955](https://github.com/defilantech/LLMKube/commit/8dab955a2d1e728fe8a9b1b2971a4906454d71c3))
* Suppress Endpoints API deprecation warnings ([e70a4b3](https://github.com/defilantech/LLMKube/commit/e70a4b391725a70a82d78d47a7d4f6d2b898dcc8))
* Update operator deployment to use correct container image ([00fee75](https://github.com/defilantech/LLMKube/commit/00fee7580b3661259e8c09491739a86f685da6e9))
* Update operator deployment to use correct container image ([4c67a78](https://github.com/defilantech/LLMKube/commit/4c67a7806232c687b7b2450660735d9265d507b8))
* Update version.go to 0.2.1 and add automation for future releases ([8dd613d](https://github.com/defilantech/LLMKube/commit/8dd613d7de88f93e150930ea11f6aad3760b792a))
* Update version.go to 0.2.1 and add automation for future releases ([2ff68bd](https://github.com/defilantech/LLMKube/commit/2ff68bdc0e40ab9ee8337403af649fda7354ad7c))
* Use simple v* tag format for releases ([#62](https://github.com/defilantech/LLMKube/issues/62)) ([bda9f19](https://github.com/defilantech/LLMKube/commit/bda9f19157e8ececd995e7488b751fdeb53cf144))
* Use workspace path for kubeconform validation ([fc066d8](https://github.com/defilantech/LLMKube/commit/fc066d8d0f9175382fa7cfab5f40c755739e175f))


### Documentation

* Add CLI option to quick start, keep kubectl as fallback ([f6829ee](https://github.com/defilantech/LLMKube/commit/f6829ee44a33e114921fbc60557f1268e144e22d))
* Add release notes for v0.3.2 ([177abf8](https://github.com/defilantech/LLMKube/commit/177abf812f220cd4a4b203a978a71c997bfdb5b6))
* Add release notes for v0.3.2 ([ca1bb12](https://github.com/defilantech/LLMKube/commit/ca1bb12f0e99392e91fb99a9e946138d8d466674))
* Add release notes for v0.4.0 ([144b960](https://github.com/defilantech/LLMKube/commit/144b9603fd6f96ef65d7ff83a2e72dc6c186a7ae))
* Add release notes for v0.4.0 ([a61321f](https://github.com/defilantech/LLMKube/commit/a61321f74add8fba1651b25b134e77468f8e8d43))
* Overhaul README and roadmap for public launch ([b42c17e](https://github.com/defilantech/LLMKube/commit/b42c17e1fd796b15976ea81d700f751da85041dc))
* Update binary download links to version 0.2.1 ([fad530a](https://github.com/defilantech/LLMKube/commit/fad530a58384787d480146bdac27f26256a04d82))
* Update binary download links to version 0.2.1 ([63bb0fa](https://github.com/defilantech/LLMKube/commit/63bb0fa1937afe0ff7fc0fe1c569b64459d360b7))
* Update Helm installation to use GitHub Pages repository ([477e037](https://github.com/defilantech/LLMKube/commit/477e037a41dca72347b98a3ed1995dbebb30189c))
* Update MODEL-CACHE.md for per-namespace PVC pattern ([0be3f46](https://github.com/defilantech/LLMKube/commit/0be3f4697fd249aba4e9120de93fe0d5942a3f90))

## [0.4.2](https://github.com/defilantech/LLMKube/compare/llmkubev0.4.1...llmkubev0.4.2) (2025-11-26)


### Bug Fixes

* Resolve staticcheck SA5011 lint errors and update CONTRIBUTING.md ([#60](https://github.com/defilantech/LLMKube/issues/60)) ([c0b5824](https://github.com/defilantech/LLMKube/commit/c0b5824fa3c42a547c1c760c7dbb5dd68bd4e89f))

## [0.4.1](https://github.com/defilantech/LLMKube/compare/llmkube-0.4.0...llmkubev0.4.1) (2025-11-26)


### Features

* Add benchmark command and reorganize documentation ([58307be](https://github.com/defilantech/LLMKube/commit/58307bece720644bbdf1e27026a90279b9009c51))
* Add benchmark command and reorganize documentation ([ac8888e](https://github.com/defilantech/LLMKube/commit/ac8888ea2ac41f90ebd6b529deea86b2fa67f24f)), closes [#6](https://github.com/defilantech/LLMKube/issues/6)
* Add persistent model cache to avoid re-downloading ([83f844f](https://github.com/defilantech/LLMKube/commit/83f844f7b8ca18c2eed407b0f6995f2dc13e0965)), closes [#52](https://github.com/defilantech/LLMKube/issues/52)
* Add Release Please automation and version-agnostic docs ([dc2d54e](https://github.com/defilantech/LLMKube/commit/dc2d54ea15f936a62b6fa1d382c1f606d97a5610))
* **helm:** Add image digest support for production deployments ([a38801d](https://github.com/defilantech/LLMKube/commit/a38801dd61d5f6606209577744cc5376bf1eb626))
* Implement automatic port forwarding for benchmark command ([472b3ae](https://github.com/defilantech/LLMKube/commit/472b3ae74b73d1d55d5a8a2051625ed1c3834ad9))
* Persistent model cache with per-namespace PVC support ([ab04261](https://github.com/defilantech/LLMKube/commit/ab0426161e3765e539e82ccbf864da943974f199))
* Support per-namespace model cache PVCs ([c3cb891](https://github.com/defilantech/LLMKube/commit/c3cb891dc74c3718f495068c98418d84c78b6da9))


### Bug Fixes

* Add cacheKey to CRD and restrict cache to llmkube-system namespace ([464c23d](https://github.com/defilantech/LLMKube/commit/464c23d07bffebcab8cda58d8ce8d00ad8d4ecba))
* Address lint issues in benchmark command ([bf80610](https://github.com/defilantech/LLMKube/commit/bf806107c664425d9f8a4a3056600ba6ec95b34e))


### Documentation

* Update MODEL-CACHE.md for per-namespace PVC pattern ([0be3f46](https://github.com/defilantech/LLMKube/commit/0be3f4697fd249aba4e9120de93fe0d5942a3f90))

## [0.3.0] - 2025-11-23

### Added

#### Metal GPU Support for macOS (Apple Silicon)
- **Native Metal GPU Acceleration**: Full support for Apple Silicon (M1/M2/M3/M4) GPUs
  - 60-120 tok/s generation on M4 Max (Llama 3.1 8B: 40-60 tok/s, Llama 3.2 3B: 80-120 tok/s)
  - Native llama-server processes with Metal GPU offloading
  - Hybrid architecture: Kubernetes orchestration + native Metal performance
- **Metal Agent**: Background daemon for macOS that manages llama-server processes
  - Watches InferenceService CRDs and spawns native processes
  - Automatic Service and Endpoints creation for cluster integration
  - Health checking and process lifecycle management
  - Configurable via LaunchAgent (deployment/macos/com.llmkube.metal-agent.plist)
- **Platform Detection**: Automatic detection of Metal availability and GPU capabilities
- **CLI Metal Support**: `--accelerator metal` flag for one-command Metal deployments
  - `llmkube deploy llama-3.1-8b --accelerator metal`
  - Automatic GPU layer configuration and optimization
- **Multi-Accelerator Support**: Unified CLI for CUDA (cloud) and Metal (local) deployments
  - Same Kubernetes CRDs work across both platforms
  - Test locally on Mac, deploy to cloud with same configs

#### Developer Experience
- **GoReleaser Configuration**: Multi-platform CLI builds for macOS, Linux, Windows
  - Separate Metal agent binary for macOS (Intel + Apple Silicon)
  - Automated release workflow with GitHub Actions
- **Metal Quick Start Guide**: Comprehensive guide at `examples/metal-quickstart/README.md`
  - Architecture diagrams and explanations
  - Step-by-step setup instructions
  - Troubleshooting and performance tuning
- **macOS Deployment Guide**: Production deployment instructions at `deployment/macos/README.md`

### Changed
- **Deploy Command**: Enhanced to support Metal accelerator alongside GPU flag
- **Service Registry**: Added support for manual Endpoints management to bridge native processes

### Fixed
- Endpoints API deprecation warnings (SA1019) with appropriate nolint directives
- Metal agent linter issues and production stability improvements

### Documentation
- New: `examples/metal-quickstart/README.md` - Metal GPU quick start guide
- New: `deployment/macos/README.md` - macOS deployment and setup
- New: `cmd/metal-agent/main.go` - Metal agent binary implementation
- New: `pkg/agent/` - Agent, executor, watcher, and registry implementations
- New: `internal/platform/detect.go` - Platform and GPU detection
- Updated: README with Metal support documentation

## [0.2.2] - 2025-11-23

### Added

#### Model Catalog (Phase 1)
- **Pre-configured Model Catalog**: 10 battle-tested LLM models with optimized settings
  - Small models (1-3B): Llama 3.2 3B, Phi-3 Mini
  - Medium models (7-8B): Llama 3.1 8B, Mistral 7B, Qwen 2.5 Coder 7B, DeepSeek Coder 6.7B, Gemma 2 9B
  - Large models (13B+): Qwen 2.5 14B, Mixtral 8x7B, Llama 3.1 70B
- **Catalog CLI Commands**:
  - `llmkube catalog list` - Browse all available models with specifications
  - `llmkube catalog info <model-id>` - View detailed model information
  - `llmkube catalog list --tag <tag>` - Filter models by tags (code, small, recommended, etc.)
- **One-Command Deployments**: Deploy catalog models without specifying source URLs
  - `llmkube deploy llama-3.1-8b --gpu` - No need to find GGUF URLs
  - Automatic application of optimized settings (quantization, resources, GPU layers)
  - Flag overrides still work for customization
- **Embedded Catalog**: YAML catalog embedded in CLI binary for offline usage

#### Developer Experience
- **Enhanced Deploy Command**: Made `--source` flag optional for catalog models
- **Smart Defaults**: Catalog models come with pre-configured CPU, memory, GPU layers, and quantization
- **Better Error Messages**: Helpful suggestions when model not found in catalog
- **Documentation Updates**: README showcases catalog feature prominently

### Changed
- **CLI Help Text**: Updated deploy command examples to highlight catalog usage
- **README**: Added catalog section to features and quick start

### Fixed
- Line length and linter compliance in catalog implementation
- E2E test binary path for catalog tests

### Documentation
- New: `pkg/cli/catalog.yaml` - Embedded model catalog with 10 models
- New: Comprehensive unit tests (13 test functions, 50+ test cases)
- New: E2E tests for catalog commands
- Updated: README with catalog usage examples
- Updated: Deploy command help text with catalog examples

## [0.2.0] - 2025-11-17

### Added

#### GPU Acceleration (Phase 0-1)
- **17x Performance Improvement**: GPU-accelerated inference on NVIDIA GPUs (L4, T4, A100, V100)
  - 64 tok/s generation on Llama 3.2 3B (vs 4.6 tok/s CPU)
  - 1,026 tok/s prompt processing (66x faster than CPU)
  - 0.6s total response time (17x faster than CPU's 10.3s)
- **Automatic GPU Scheduling**: GPU resource requests, tolerations, and node selectors configured automatically
- **GPU Layer Offloading**: Automatic detection and configuration of optimal GPU layer count
- **CLI GPU Support**: `--gpu` flag for one-command GPU deployments
- **Multi-GPU API**: Future-proof CRD design supporting up to 8 GPUs per model
- **GPU Configuration Flags**: `--gpu-count`, `--gpu-memory`, `--gpu-layers`, `--gpu-vendor`

#### Observability Stack (Phase 1)
- **Prometheus Integration**: Full kube-prometheus-stack deployment with ServiceMonitors
- **DCGM GPU Metrics**: 10+ GPU metrics (utilization, temperature, power, memory)
- **Grafana Dashboard**: Pre-built GPU monitoring dashboard (`config/grafana/llmkube-gpu-dashboard.json`)
  - 3 gauge panels: GPU utilization, temperature, power
  - 3 timeseries panels: Memory, utilization over time, power over time
  - Auto-refresh every 10 seconds
- **SLO Alert Rules**: Production-ready alerts for GPU health and service availability
  - GPUHighUtilization, GPUHighTemperature, GPUMemoryPressure, GPUPowerLimit
  - InferenceServiceDown, ControllerDown

#### Infrastructure & Testing
- **GKE GPU Cluster Terraform**: Complete GPU cluster setup with NVIDIA L4 GPUs
  - Spot instance support (~70% cost savings)
  - Auto-scale to 0 for cost optimization
  - NVIDIA GPU Operator installation
- **E2E Test Suite**: Comprehensive 8-test validation suite (`test/e2e/gpu_test.sh`)
  - GPU scheduling verification
  - Inference endpoint testing
  - GPU metrics validation
  - Alert rules validation
- **GPU Quickstart Example**: Complete working example (`examples/gpu-quickstart/`)
  - Model and InferenceService YAML files
  - Automated test script
  - Comprehensive documentation with troubleshooting

### Changed
- **Controller Image**: Updated to support GPU layer offloading automatically
- **CLI Deploy Command**: Enhanced with GPU-specific flags and auto-detection
- **Documentation**: Complete rewrite of README, launch materials, and performance benchmarks
- **Version**: Bumped from 0.1.0 to 0.2.0

### Fixed
- **GPU Layer Offloading**: Controller now correctly applies `--n-gpu-layers 99` for automatic offloading
- **CUDA Image Selection**: CLI automatically selects CUDA image when `--gpu` flag is set

### Performance
- **Llama 3.2 3B Q8_0 on NVIDIA L4**:
  - Generation: 64 tok/s (17x faster than CPU)
  - Prompt Processing: 1,026 tok/s (66x faster than CPU)
  - Total Response: 0.6s (17x faster than CPU)
  - GPU Layers: 29/29 (100% offloaded)
  - GPU Memory: 4.2GB / 24GB
  - Power: 35W
  - Temperature: 56-58°C

### Documentation
- New: `RELEASE_NOTES_v0.2.0.md` - Comprehensive v0.2.0 release notes
- New: `examples/gpu-quickstart/` - GPU deployment quickstart guide
- New: `config/grafana/llmkube-gpu-dashboard.json` - GPU monitoring dashboard
- New: `config/prometheus/llmkube-alerts.yaml` - SLO alert rules
- New: `test/e2e/gpu_test.sh` - E2E test suite
- Updated: `README.md` - GPU sections, performance benchmarks
- Updated: `ROADMAP.md` - Phase 0-1 completion status
- Updated: `LAUNCH_ANNOUNCEMENT.md` - GPU-focused launch messaging

### Known Limitations
- Single-GPU only (multi-GPU coming in Phase 2-3)
- NVIDIA GPUs only (AMD/Intel support planned for later sprints)
- GGUF format only (SafeTensors planned)
- Tested primarily on GKE/EKS (other K8s distributions should work)

## [0.1.0] - 2025-11-15

### Added
- **Kubernetes Operator**: Complete operator implementation with Kubebuilder
- **Model CRD**: Define LLM models with source URLs, quantization, and hardware requirements
- **InferenceService CRD**: Manage inference deployments with replicas and resources
- **Model Controller**: Automatic model download from HuggingFace and other HTTP sources
  - GGUF format support
  - Size calculation and validation
  - Path management and status tracking
- **InferenceService Controller**: Automatic deployment and service creation
  - Init containers for model downloading
  - Service creation (ClusterIP, NodePort, LoadBalancer)
  - OpenAI-compatible endpoint routing
- **CLI Tool**: Basic CRUD operations
  - `llmkube deploy` - Deploy models
  - `llmkube list` - List models and services
  - `llmkube status` - Check deployment status
  - `llmkube delete` - Remove deployments
  - `llmkube version` - Version information
- **Inference Runtime**: llama.cpp integration
  - Automatic model download via init containers
  - OpenAI-compatible API (`/v1/chat/completions`)
  - CPU inference support
  - Streaming and non-streaming responses

### Performance
- **TinyLlama 1.1B Q4_K_M on GKE CPU nodes**:
  - Model size: 637.8 MiB
  - Prompt processing: ~29 tokens/sec
  - Token generation: ~18.5 tokens/sec
  - Cold start (with download): ~5 seconds
  - Warm start: <1 second

### Documentation
- Initial `README.md` with installation and usage instructions
- `ROADMAP.md` with development plan
- API documentation for CRDs
- Architecture overview in README

---

**Release Links:**
- v0.2.0: Full release notes at [RELEASE_NOTES_v0.2.0.md](RELEASE_NOTES_v0.2.0.md)
- Repository: https://github.com/Defilan/LLMKube
- Issues: https://github.com/Defilan/LLMKube/issues
- Discussions: https://github.com/Defilan/LLMKube/discussions
