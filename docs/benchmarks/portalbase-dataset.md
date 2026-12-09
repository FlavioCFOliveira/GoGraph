# Portal BASE dataset and its GoGraph graph model

Dataset reference for the sprint 380 benchmark (rmp #3298). It states where the
Portal BASE open data is published, what each file contains as measured on the
2026-12-06 snapshot, the normalisation rules that ingestion (#3299) applies, and
the labelled property graph the data maps to. Every number below was computed
from the downloaded files.

## 1. Source

| Item | Value |
|---|---|
| Publisher | IMPIC – Instituto dos Mercados Públicos, do Imobiliário e da Construção |
| Origin | Portal BASE (`www.base.gov.pt`), records registered by contracting authorities directly or through e-procurement platforms |
| Portal | `dados.gov.pt` (udata API `https://dados.gov.pt/api/1/datasets/<id>/`) |
| Licence | `other-pd` — "Outra (Domínio Público)" on all four datasets |
| Update frequency | weekly (API field `frequency`) |
| Snapshot used | resources last modified 2026-12-06 |

| Dataset | API id | Resources |
|---|---|---|
| Contratos Públicos – Contratos de 2012 a 2026 | `66d72d488ca4b7cb2de28712` | `contratosYYYY.zip` (one JSON array) and `contratosYYYY.xlsx`, 2012–2026 |
| Contratos Públicos – Anúncios de 2012 a 2026 | `66d72fbc58cd7a63dae28712` | `anunciosYYYY.json`, `anunciosYYYY.xlsx`, 2012–2026 |
| Contratos Públicos – Modificações Contratuais de 2012 a 2026 | `668d65dbcb1b953e80198435` | `modcontratsYYYY.json`, `modcontraYYYY.xlsx`, 2012–2026 |
| Contratos Públicos – Entidades | `67d80b2c4750b888116940fb` | `entidades.json`, `entidades.xlsx` |

The older dataset "OCDS - Portal BASE" (`5ddfab79454ae30a543925b3`) has no
resources and is not used. "Contratos Públicos na Saúde" is a sector subset and
is not used.

### 1.1 Storage and download rule

* The data is **never committed**. It lives under
  `/Volumes/DataAUX/datasets/portalbase/raw/`; inspection scripts under
  `/Volumes/DataAUX/datasets/portalbase/scripts/` and measured outputs under
  `/Volumes/DataAUX/datasets/portalbase/profile/`.
* Ingestion downloads on demand and verifies each file against the sha256 below.
* Resource URLs embed the publication timestamp and change every week. The URLs
  below pin the 2026-12-06 snapshot. To fetch a newer snapshot, resolve the
  current URL and sha1 from the API (`resources[].url`, `resources[].checksum`)
  and re-measure this document.

### 1.2 Files (2026-12-06 snapshot)

All 92 resources were downloaded; each matched the sha1 published by the API.
`Rows` is the number of JSON array elements, or of xlsx data rows. Each xlsx
holds one sheet (`Sheet1`) with a header row.

| File | Bytes | Rows | sha256 | API sha1 |
|---|---:|---:|---|---|
| `anuncios2012.json` | 9096017 | 6682 | `0617fb3a032a9edf6ba17ebf977a401017c8c1897ffb4f827c3491f77341a5fb` | `5159d845e1653c53605b4654f526e5fcb0d03414` |
| `anuncios2012.xlsx` | 1624698 | 6682 | `ad765d41d58c88374be1a7d3b8d1d3f948575adfda2d45c6c5b367e776a2300e` | `c600b349f7d8c8054bde438211315f9bc75a86b5` |
| `anuncios2013.json` | 12100834 | 8221 | `affa786a3270d4212be88f8a2d4847165c2343a634290ae9f6900d4524a8261f` | `ff308bef784303b0f538ed531651c34a86d2beb0` |
| `anuncios2013.xlsx` | 2052751 | 8221 | `52096522c63d2d239756e1479b1e8ae6e950a8fe3f330f5e93fe8a8a552ffc3e` | `9debb9171eb1fc865d851ae13988daf7e6656192` |
| `anuncios2014.json` | 13993346 | 9097 | `e54cca4383c9a25bcacec1dba6def586111760dde8de7e1cad6154ec6c9af1de` | `ae828cb6051595ca547d6f8de313071b98dfff10` |
| `anuncios2014.xlsx` | 2298129 | 9097 | `cec0530cc6a5695a290f0fa77bbea0414180ce290a1d3d0e749c7a7260dc34d4` | `00f7ed8ff0d335bec871d9f53013622b24efc023` |
| `anuncios2015.json` | 13814549 | 9563 | `c8714e98a4137dbdab1ac48bc565922208b20758e57ff3d14b537a072e128ee1` | `0c1cb6c25d459296ea11cbeeffb61c3eff1470d7` |
| `anuncios2015.xlsx` | 2342317 | 9563 | `32d5ca062fda78e753018ff9042602d0242e4d085820b8413a806c066a2f5fa6` | `dd466a43a9b72e8a3cd33693e3501375f7911b7f` |
| `anuncios2016.json` | 16216470 | 10542 | `ea61092a9e05431ce20cfb36eec94383e6bd99b18b6bbec92abc53e7ec55e058` | `cbd801eabc8a18a1931a6f95a704b3edf33459d0` |
| `anuncios2016.xlsx` | 2644726 | 10542 | `6a0165897bdda7c2952595546874a15edcc1c83bae798b9d714a541fbf933ad4` | `3884189348bcf03f781a1a0ba76b687eeb5e2889` |
| `anuncios2017.json` | 19837037 | 14065 | `67b7e4ce763ec6d19418248c4bb3abddaa203d1c16720b25e254b5217e8026a2` | `50ebfae401ea9d27aebd437b3eb7afe4ce36ab68` |
| `anuncios2017.xlsx` | 3362489 | 14065 | `69c231ba430371af03a767b8856e54d8737504a2e109bb26eed15a887ef78357` | `4a49290536daa0beff7eb536ca39689dab604f14` |
| `anuncios2018.json` | 24145928 | 13789 | `3f3d4dd134a3ac64d227aba857c4fdc6b751324334d0daad5644e0eb0921468e` | `eb996f09431cfe2f94e418e2f9ffc40a66e9d776` |
| `anuncios2018.xlsx` | 3554144 | 13789 | `cc9fa853e811690b51375c32ab584335bb3a5c96ff27fb155adbcd3c70317de4` | `090dcad0f8e9f109c78cfc7b4f5689a1e47cc430` |
| `anuncios2019.json` | 28969193 | 17356 | `c304605fa1c127204cdc67012ea9fbe11e5dba1ade96fad6566e571f90d88133` | `09c0bb9bbbd20962095a17189e0f872c50739986` |
| `anuncios2019.xlsx` | 4401218 | 17356 | `072fe868b89f001878d9b4a47cb45343bd0673f65512ab928718233585204a18` | `e9508a107f060fb5cfb5c1b2d02be283ddbc5ea4` |
| `anuncios2020.json` | 31442517 | 19129 | `e37d24f5055b5f3e63082f51a2c046eedb619e12c99f540d4bd1cd2e71973d3d` | `5986c958e37d33f0b6c8ed35ab1e7ad57d2be358` |
| `anuncios2020.xlsx` | 4864901 | 19129 | `96a1936d8919a0f0d61d59634c77cef70f22c2161428849ab05fa9e5f45f1949` | `08446391a85db88f366565c6c9b4097821b69e7f` |
| `anuncios2021.json` | 36113311 | 19660 | `191c775a6c6da99e3514d1278c2a320096bc9150b9a575a888bddaf4313ae799` | `c9f6693b619a76a5fb3be1887a3c560c5f22cb93` |
| `anuncios2021.xlsx` | 5237806 | 19660 | `15b3b39340ec3f5e881f1137c2690ac0f191421ce357c18b46388ef9919cb1b4` | `1e46f46df15bcd7a0114fa699826b2ccfc6c2b83` |
| `anuncios2022.json` | 68257477 | 21116 | `15ccba6ca46a874c5bfe2e700a59524cc3583c34b560b2c4cdb64b38d0c4ea68` | `af9cef9606969bc6bcda6dfbb5c23e0641a40faa` |
| `anuncios2022.xlsx` | 6691882 | 21116 | `e8362abcc2480d9529c2d1e27e31ef7fa27efabe00234433fadd42248d6e43ab` | `a1f15cc1bd1b9d453bd85813e605a128b27717f5` |
| `anuncios2023.json` | 95798029 | 31029 | `5c4caa145ac3226c2e91e60ea513db1ea0474f83d1f690d1db14d0b10749e934` | `cd381dec78df8000993f76938329fe777592f6c8` |
| `anuncios2023.xlsx` | 9581990 | 31029 | `e3f72f177bbb4ea123ae9cc16a4e64174ad3df8e1698851796e622497d285ea2` | `9773ccab73383c6ed25fc2a3b0900b3a8bd4f29d` |
| `anuncios2024.json` | 70647502 | 28196 | `6f2e43523c725ccfcee7806d5bd9c706c40128cc17ac34062b242cbd9da02b65` | `c7d6495e9d931c5aa22332ed71e9130785e95f32` |
| `anuncios2024.xlsx` | 8930468 | 28196 | `ef084f3a601047cf447031f78cea93f81f90cc470f015405d69bf08c43c471b5` | `4e9d2b9ecec98e740ba19ce16ed823139087f444` |
| `anuncios2025.json` | 82453720 | 33488 | `d157b253c2709db403fbc593d5e299fe2ed60a4f84a99304b3fa855182772857` | `352183fff916c7c9b151e07186411ae601e9ee9d` |
| `anuncios2025.xlsx` | 11627509 | 33488 | `0a882c263b00d51e0d9ad583cf618389b8ee3d5272d50d4a5f1041028266098d` | `ef28b7db494790f0880c05bd292effba536c60b1` |
| `anuncios2026.json` | 67334668 | 28441 | `b696dc0860e7c0f555392d256c390bf85f33cd5eb903d32c647f31cdc38eee5d` | `62b58f381dfa74dc496e226199a55d3e21941280` |
| `anuncios2026.xlsx` | 9763936 | 28441 | `6cbb98da4b399ae149c6c3f32d86a0cdb8350806a14b6777a3f45e3d0be3d8b1` | `88e75bfad2692800896f19f4307e6e828b135612` |
| `contratos2012.xlsx` | 24455689 | 64783 | `ddc631f72602d5666fdf46007eee9123ebd0d666a160fd5921be594dcad691b5` | `c548a1366a1b72e0903f1b79356a50e683398c5f` |
| `contratos2012.zip` | 15945221 | 64783 | `1b096736b643ddba6e81c287720f087bc841a6a35f705260786c1948f6030cc2` | `0156f0248852b5fa69cad2cce89dbeed21f2e0b6` |
| `contratos2013.xlsx` | 31554920 | 83217 | `da96e905431f441153a20d32d09d9c9f0ac6a6bf51e5891543e66b42d0a75f05` | `fd36252f5f5b3b57d624bf38bf792a1c9b32ad60` |
| `contratos2013.zip` | 20196090 | 83217 | `85416277b231a66ecadfbd1f4ab22d23e58aacc673bab32b938ffd23582ca98c` | `34562fab9db1085c9cd15aa0da65be4e67108d0e` |
| `contratos2014.xlsx` | 39045421 | 102516 | `5bdae3c4f8eca7fcf6417d8b1d3006b53d24afd9bbf07e3f73392b8e91504f0d` | `3bc997d628e7e220cf3ea62371b531bc6132c16b` |
| `contratos2014.zip` | 24407092 | 102516 | `3c6797f47233563b683993899e52b201d149b631f77077a5b55142ce24a47a3e` | `f8b5b318a89b36e23859ae2098e8539cd428745c` |
| `contratos2015.xlsx` | 41196284 | 107636 | `e30464e0d75192dc3ae1a779d531739312e6733764a52baecaa485ceb08aec8d` | `514e97c53851ef6c7e64d33e1810372bcb7b0feb` |
| `contratos2015.zip` | 27064445 | 107636 | `a99241e9d7706ef5ccc37fcbb10b9bb15673e187010f4b03bd242ee08e44c5d9` | `223dce3e2b575c72b069475d7c4c043d0336c864` |
| `contratos2016.xlsx` | 45882638 | 114897 | `6efff850c39d98d1adc36fdd6a312026091053efda1e04452e1225f12bfc75ad` | `208f311239076ee006f26454e55f88e999a5c3b8` |
| `contratos2016.zip` | 33929895 | 114897 | `dfec45afb934fa0e261cbaf40cb258a3b157bf04a9fb951b893be7e1ee7faf99` | `ca8c43e4dc1c399ce596e57aeedfbf3cb37eba40` |
| `contratos2017.xlsx` | 50880463 | 128583 | `fd51c3f3d8cae4a145394533f1fb892233b5558f7a6d4c5cbfbaf4873fd16726` | `644c1e623203a3680765a61d6822260aa2c2f6e5` |
| `contratos2017.zip` | 37681816 | 128583 | `6d3f10ab9cb9700fa8bdb410a0dd6d18784ca9a01bbb910dd381d47fcdbbc9cd` | `fc2cb40cc18f8bf0582d7d1c16f4c3183a8f9b0c` |
| `contratos2018.xlsx` | 49074246 | 127883 | `6d9a3f3cba92bd0149b83adc675e14060c4abdc1b326737d92f223584b8662ba` | `13eeb74246f9649e54cdb31b8e7f492552f1dd64` |
| `contratos2018.zip` | 36589244 | 127883 | `c2c3580aa0bece74bcf0e787b52b3cfed2130ae84e7fb1f403d63f5e44c34ea6` | `c2ab37178e262232c035a8a6f2dd38b4ce3142fa` |
| `contratos2019.xlsx` | 54206955 | 145502 | `4ec39cf94b0eb4e87b71ddca231e4cce2b4ab06a24d3cdcbf270d4110d5450ab` | `c098939e933b4d54dd315b9cb3cf07debb83fc1f` |
| `contratos2019.zip` | 36596586 | 145502 | `5e7e6fb32025a15e59acc5644e43a42cddd8af73ff08315af186db75f9ca1f89` | `dd8d6133e4dfcd6f6c43615de373f5ebcc9c83bd` |
| `contratos2020.xlsx` | 64228074 | 176493 | `bb1ae9fca81f35aecb4406e1f269938546e131de97cf4a0ee29897c44a1df039` | `02628cf1a5a30ef83dc89889cf09aa75eefe576b` |
| `contratos2020.zip` | 43712336 | 176493 | `a7f3626f6ab59f9495fcc4a3c1d3dc83fbf27d36f16a062715e399d093ce3aa3` | `8eb9ff5cab36f0b7f91f77381eddf65447981bf8` |
| `contratos2021.xlsx` | 71138368 | 187387 | `9af1c65e3978d2d915598c90ccf742e768e2216f18dd0f22b160e260fbc47d29` | `65739839485b8bda8c5fc66e1c524e84ae460b26` |
| `contratos2021.zip` | 50067280 | 187387 | `5436e111433ca1fbfee8eb11559af71be8ebeed08188bce10ff5d9a1865b5c65` | `a8dc7b2eb7dae9ac23db2048b45c9172f45a70e7` |
| `contratos2022.xlsx` | 67948769 | 176527 | `573ffd0adc933a55f4ec0ec296fbe980b42d095a37417582dc8f2716addf259b` | `2e3b3a18fb0dc3a53644ecfdbb34a359f1a506e9` |
| `contratos2022.zip` | 49340791 | 176527 | `841bf44163c7c4df12e3bf4795c00804eb7a12706377a0708dea444450da423f` | `29484576572474d4d99bc0a77be83f65595194f0` |
| `contratos2023.xlsx` | 74839451 | 192158 | `9ada7f2d654cfffc45e902e8e54ffb37fa8aab1765e31ca95ae464a3b81dfa9d` | `4c0594cd772ef8370881aa0effae7294c697e4a7` |
| `contratos2023.zip` | 54986978 | 192158 | `9e5184bf62552f7f21fa0b8d70839a975927aaaac2241925f5d56e4e746709e0` | `04a1dab89517a08eba7345f96658f51a08edafbd` |
| `contratos2024.xlsx` | 86401153 | 226506 | `9ef7bf9ed59883577207bad02655feaef389056614d02bda45e504310d34f146` | `b1867c1f1ee237a8c0ff0f3e6d9eec63f9d5edd3` |
| `contratos2024.zip` | 62849244 | 226506 | `1940ea1fdbc3dd7151ea683276a192387a5d115bbe0f6d879f979deba9451488` | `11f92b65de2f560813afe098547e4ddafa908398` |
| `contratos2025.xlsx` | 97250443 | 248420 | `fbe99a0728811e0c665c1796fade2fa456631b11340e0862b44f721df6ed4c6b` | `e43a62ff470b68d5ae2ec9afd7fcc9e4ecdda1d6` |
| `contratos2025.zip` | 77771009 | 248420 | `51f7a4b914d35f6502843b08e219388d0f79b3f0fe2f1c67b20badcfa2df5a35` | `0833f0502e451d65aa8362ba3fd5a7af6e195a2d` |
| `contratos2026.xlsx` | 88951711 | 226842 | `71576731fdee91e093d907d8b75406ae4c963bf56a4817fdef6ef983da4f532b` | `034e3c6262e788663441f5ef96bc80d8dcd4d21d` |
| `contratos2026.zip` | 74126687 | 226842 | `2edb6ed79edf11bc0f46e49465f41bd9bf614746c43cb9080785acc71af5fe65` | `ba8a464f9cfd3500526c581e5f27a8bf4f967907` |
| `entidades.json` | 52080085 | 218667 | `b25852948b05fb4cf869161d1a4dfc3f0716a7411fcd94790f9ba18788a97785` | `02069c66884613269269d4e4bf668a663cc05b48` |
| `entidades.xlsx` | 14376210 | 218667 | `86af2e4f7105f873a3ec77190308ad615ecf489749e9ee9d4326539fe3e22845` | `9e9583d083dad0be99f3fe04b4226cbd892abb5d` |
| `modcontra2012.xlsx` | 47260 | 534 | `c33068aadc0ff8ec255a88ef1385f6923b161f5109931f739d513a7844fef27b` | `036f38d52493a3a04d2ebf336b3fa6f059f91f37` |
| `modcontra2013.xlsx` | 59834 | 738 | `72712c2a369655d6df0b609b49ca3fa349631e088fdfc1374c0c96356b8e490f` | `aa0eb00f2b36b9d2dbb47bac3f0dd42c1ca7dfd5` |
| `modcontra2014.xlsx` | 74887 | 974 | `ab18eeb3cf0cbb4f789f95d8c49eeeda8f88ce20a83d2076fb831fe2327f1df3` | `739be2e20ad8c3b7a2d678a95327b892739550a4` |
| `modcontra2015.xlsx` | 81619 | 1093 | `0b1a28d4aaef6939a4cb3598c53dea0c9b5b770746d7d2bb5a22700b2ec48d7b` | `9d5124d501a2bd5a2626ed9ca0a92c071a0a12bb` |
| `modcontra2016.xlsx` | 93420 | 1270 | `32d39436a4605858d67d0a29a3606e124fa0bc7bafa78b7064cf82ca223ead8f` | `8937c21a3c805fc47e407e6d18590985a6010fea` |
| `modcontra2017.xlsx` | 123909 | 1755 | `95bda76fccdd358b2c67cc450c75521fc1a2820925d7f90ad524001114fb86e2` | `8e60e59ce67552b4eebdffea295126d7218d0508` |
| `modcontra2018.xlsx` | 185614 | 2733 | `bf30d33e23bf93a2d2b8561d5e9746725427f4535bb5b6a7e6fdf58cb92f4f89` | `16be031d84b3836916ed0df17039019742f5128b` |
| `modcontra2019.xlsx` | 253848 | 3793 | `209fe4cc3318f4d6bd8d7347c0d34cbb0c173846ea287e8f64b1f7675a4096cd` | `79a9b826f7f446ce070900033cf287413ed60637` |
| `modcontra2020.xlsx` | 510803 | 6663 | `824cee84b9cccb9c9564e74059aafee613283192f98637c2d9a85004e836ac22` | `29919235f2860015da20db2b76671d572c24f7f5` |
| `modcontra2021.xlsx` | 649622 | 10145 | `91421f2bf8f9cb36be2a84c96cb72251e7ec7e01bad4a99e58cfd13a141d1ad8` | `3140532839e98b33ea62f22ea94b6c4386633178` |
| `modcontra2022.xlsx` | 680017 | 10679 | `41bc05191fee7fb22df85dba214343481f781366ca6f2144be94ba7eeca69c6a` | `b8e7678ec9295e4ce347e9780ad6884e17b98ead` |
| `modcontra2023.xlsx` | 905252 | 13892 | `dc652f007109ce4f4f0ba52bbf2fd7842c3c1aba905f0f6a05c0c654d8c431ba` | `45b59a94f7373a4289a52fee0c32f1ac6e59ae6f` |
| `modcontra2024.xlsx` | 1010100 | 15928 | `3824d6906c47b6c3c75b12ace22fb48554fdeee53a83cf10453ee2b8c59b9a70` | `de880621df99c07ea8377d5798ed43c846af2e17` |
| `modcontra2025.xlsx` | 987071 | 15622 | `47dbd21aa52f4cdee1798acb621a384f40afcebf414c3ecb2dcff2e5d94030ad` | `741d1faf3e61c02741f1a30401d0d7de199bb256` |
| `modcontra2026.xlsx` | 365831 | 5648 | `278a473102674af4ecb9cfd049fc2322e2b0ba3cee867b41c95be4bdf700eef6` | `e98191cb66427a0b4551ec7a7a9ff1b1d7297acc` |
| `modcontrats2012.json` | 231461 | 534 | `318ecbf838ef7c41a4adeab34b2b47e39495ad73fba0c46d52a36e43e19fffbc` | `ee683807c33bb3a0dc0af59dde819b78502ec95e` |
| `modcontrats2013.json` | 314160 | 738 | `e8e8139805a82d23f2b6bf60820a0ba7829afc7360076912fe218daafd907e5b` | `e84ee9e436a42a919a5c71ba0a2a5fa348f4eb42` |
| `modcontrats2014.json` | 417805 | 974 | `6dc700f3d5b94e0b335a6c140c5c22969f81e2f766b1fa850a819a8d281154a1` | `e77a9a3ce7991909ff1cfd82ba7a5621794df78d` |
| `modcontrats2015.json` | 469644 | 1093 | `b3a95a153d7751cf6ba3490fc4b013b0b4b9d1329eb3fdea818a57cd25d48eda` | `17ff368028a3ecd3ea021f820e545d7bac9704a9` |
| `modcontrats2016.json` | 542506 | 1270 | `20354dc39b5ff77abd2e9d0b1cb49b16fc32956bd0aeb3fa8fce2b53dc73335d` | `fe2e851a31ebc27e1d8cec826c4f5c2fbceaf677` |
| `modcontrats2017.json` | 741877 | 1755 | `ec3cd20ffe9f4a226c6762759de4132eae19c3a6b25e328a5b141f7820825d8f` | `e4675219e6e77aacf5b3f27e0075c3dfb6580530` |
| `modcontrats2018.json` | 1137398 | 2733 | `67b1190d64078f26ef33a737e18fbe2101c7af17e5df33429de4a8503dd87f74` | `a60fa63c473d77daf7c8e65bc724c571d9ec5107` |
| `modcontrats2019.json` | 1558011 | 3793 | `309423188bac57ad89d82eecf8e5699c8ea4a01277e3e092537b738afdd91dee` | `57de6d35b42a9daf0377caf75163cb9adb88c12e` |
| `modcontrats2020.json` | 3565650 | 6663 | `ac1d2bb4cba0db5ef1f6143c1a10e57b90c4532cf60a0236a354f8171b3e2046` | `5fef575025e0e26b876695ae6ccc5098f57261ac` |
| `modcontrats2021.json` | 4230905 | 10145 | `3ecfce73e69a9d02b848724385e795242dc8033ba72b3b46ee49be1057918ce9` | `14dd8439ba600a1abfa12d29b7f7f6bac694b55f` |
| `modcontrats2022.json` | 4470118 | 10679 | `36d3609f93f2619354bfc6c609a53a2665cc2074cdb87026f7a15f9257537b8c` | `69ca9c5ddf7bc6bc218c24853fedb7b6986d941f` |
| `modcontrats2023.json` | 6068522 | 13892 | `abedbbae1572b751e46a3cc874149686a36918759c4b11b16528575758b21269` | `dec08859d185b0f1bd6ad8de64b17ce33b840898` |
| `modcontrats2024.json` | 6676237 | 15928 | `d1b58c595e641f68de3c775f1215dcd0611732d37faa128b545e4ba804266245` | `4d86237e3cc8d4d1219dad3bba903545902564e5` |
| `modcontrats2025.json` | 6503909 | 15622 | `611a4a24517b0aacbf78b5326e3a12f6ffd4ec73f3c1688fff6afc8b61bd4599` | `c186e3b3766f86079acc0676ce07fbb07105c5b8` |
| `modcontrats2026.json` | 2411228 | 5648 | `578ac5618a6b4f00baf321c717fa78642ea99134b6b02911748a3f9797fd6202` | `43e74f7a4008c719ae564987cf2d002a474b0045` |

Total: 92 files, 2 313 343 674 bytes. Download URLs, in file-name order:

```text
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-101005-137577d4/anuncios2012.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150030-928a2b34/anuncios2012.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-101003-6f6902b1/anuncios2013.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150031-7d1f604e/anuncios2013.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-101002-b1107f30/anuncios2014.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150031-89fc499a/anuncios2014.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100959-d0ebc63e/anuncios2015.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150032-55eb7ca6/anuncios2015.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100957-e1c7d235/anuncios2016.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150033-e1a2e029/anuncios2016.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100954-527fd893/anuncios2017.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150034-858d3a3b/anuncios2017.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100951-d32b3c7b/anuncios2018.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150035-b927ad9f/anuncios2018.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100946-55f9e2a3/anuncios2019.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150036-4ab42b7d/anuncios2019.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100942-f55fb3e5/anuncios2020.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150037-45f07065/anuncios2020.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100936-6dd3988d/anuncios2021.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150037-3cdbd818/anuncios2021.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100930-2e9511ac/anuncios2022.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150038-b7009828/anuncios2022.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100919-188c768f/anuncios2023.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150040-d879e8a9/anuncios2023.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100902-9bad5c4a/anuncios2024.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150041-db7793fc/anuncios2024.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100850-1cb11e68/anuncios2025.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150043-9f65ece5/anuncios2025.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-100836-4c4fb594/anuncios2026.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-anuncios-de-2012-a-2026/20261206-150045-172d1eff/anuncios2026.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145757-0a5df089/contratos2012.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100825-c8aac646/contratos2012.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145803-8cca2093/contratos2013.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100822-7b4e335b/contratos2013.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145809-399d103c/contratos2014.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100819-632802e8/contratos2014.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145816-e4fd435c/contratos2015.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100815-6ea1aa91/contratos2015.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145824-0ee9ccd3/contratos2016.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100810-efabc1c5/contratos2016.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145833-62f57617/contratos2017.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100801-3285a02c/contratos2017.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145841-e04615f2/contratos2018.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100751-4e7b5529/contratos2018.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145856-561e01dc/contratos2019.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100742-638048e3/contratos2019.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145907-c43f5395/contratos2020.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100732-b95a6dd5/contratos2020.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145919-2c60566f/contratos2021.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100723-a820ef77/contratos2021.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145930-d496d53c/contratos2022.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100714-fbdae7c1/contratos2022.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145943-eb8ea225/contratos2023.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100706-48d42228/contratos2023.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-145958-cc2d3792/contratos2024.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100656-a66f563c/contratos2024.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-150014-e709fe77/contratos2025.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100646-28b909b7/contratos2025.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-150029-2a5f76a3/contratos2026.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-contratos-de-2012-a-2026/20261206-100633-954b5d3b/contratos2026.zip
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-entidades/20261206-101023-69b6f846/entidades.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-entidades/20261206-150052-757ce6f9/entidades.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150045-f8093fba/modcontra2012.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150046-7bd1201c/modcontra2013.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150046-16110f04/modcontra2014.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150046-3d9ad99b/modcontra2015.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150046-cc661ab7/modcontra2016.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150047-5781335d/modcontra2017.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150047-5cb067ec/modcontra2018.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150047-56fd114a/modcontra2019.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150048-86f8aa20/modcontra2020.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150048-ff3b73c3/modcontra2021.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150048-ac1d26a1/modcontra2022.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150049-21b6b998/modcontra2023.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150049-ed78c341/modcontra2024.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150049-86ab6f10/modcontra2025.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-150050-43ac0e82/modcontra2026.xlsx
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101015-6788e33e/modcontrats2012.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101015-d5edeff9/modcontrats2013.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101015-248f3eda/modcontrats2014.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101014-e4e97284/modcontrats2015.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101014-0677c1c7/modcontrats2016.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101014-b1b8f014/modcontrats2017.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101013-870262ab/modcontrats2018.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101013-443dec81/modcontrats2019.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101012-76ba96b4/modcontrats2020.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101012-fd00d8f4/modcontrats2021.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101010-28b78866/modcontrats2022.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101009-9a0d9542/modcontrats2023.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101008-ce9b4d5d/modcontrats2024.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101007-e95e4712/modcontrats2025.json
https://dados.gov.pt/s/resources/contratos-publicos-portal-base-impic-modificacoes-contratuais-de-2012-a-2026/20261206-101006-b6707bd2/modcontrats2026.json
```

Each contract zip holds exactly one member, `ContratosYYYY.json`; the 15
members total 6 349 904 132 bytes uncompressed (2012: 162 517 613 … 2025:
732 893 585).

### 1.3 Record totals

| Dataset | Records | Years | Key |
|---|---:|---|---|
| Contracts | 2 309 350 | 2012–2026 | `idcontrato`, unique across all files (0 duplicates) |
| Announcements | 270 374 rows, 270 207 announcements | 2012–2026 | `IDAnuncio` (75 ids repeat; see § 3.4) |
| Modifications | 91 467 | 2012–2026 | none; `idcontrato` + order (62 495 contracts, 1–20+ each) |
| Entities (registry) | 218 667 | — | none; row (see § 3.2) |

## 2. Format

* JSON: UTF-8, no BOM, one top-level array of flat objects with nested arrays
  of objects or strings. Numbers are JSON numbers except where noted below.
* Contract dates are ISO `YYYY-MM-DD`; modification dates are
  `dd/mm/yyyy 00:00:00` (time always midnight, 3 empty `modifContratoData`).
* `Ano` equals the file year in every contract; a contract file holds the
  contracts whose `dataCelebracaoContrato` falls in that year (2012 file:
  2012-01-01 … 2012-12-31).
* xlsx: dates as Excel serial days, lists flattened to newline-separated
  `key=value|key=value` text.

## 3. Data quirks and normalisation rules

### 3.1 JSON and xlsx are both required

Every xlsx row was matched to its JSON record (contracts by `idcontrato`, the
others by row order): row counts are identical in all 46 pairs. The comparison
found:

| Finding | Count | Rule |
|---|---:|---|
| Contracts xlsx column `ultActuliza` (last update, Excel serial, 2012-01-01 … 2026-12-06) is absent from JSON | 2 309 350 rows | read from xlsx → `Contract.lastUpdated` |
| JSON writes `0` where xlsx is empty: `precoEstimadoProc` | 1 913 883 | xlsx empty → property absent |
| same: `precoBaseProcedimento` | 30 | same |
| same: announcements `PrazoPropostas` | 19 536 | same |
| same: registry `totAdjudicanteValorContratIni` / `totValorContratIni` | 206 477 / 8 659 | same |
| JSON rounds money to 2 decimals where xlsx keeps the stored value (`0.215` vs `0.22`): `precoBaseProcedimento` / `PrecoTotalEfetivo` / `precoEstimadoProc` | 20 919 / 880 / 67 | take the xlsx value: its shortest decimal of at most 6 places, when it is within half a cent of the JSON value (the xlsx writes 17 significant digits, so float noise such as `48223.289999999994` is not a difference) |
| xlsx truncates list cells and says so in column `Info` (contracts) / `InfoLote` (announcements) | 1 837 / 664 rows | lists from JSON; notice → `xlsxInfo` |
| xlsx coerces text to numbers or dates (`7/2012` → `41091`, `5%` → `0.05`) | 4 033 contract cells, 32 announcement descriptions | text from JSON |
| xlsx escapes control characters (`_x000D_`) | 17 739 contract, 4 223 announcement, 3 registry cells | text from JSON |
| JSON keeps a leading `'` that xlsx drops | 179 contract, 1 199 announcement, 1 registry cells | text from JSON, kept verbatim |
| JSON `ocorrencias = true` where xlsx is empty | 9 | value from JSON |
| Modifications xlsx column `Info` | empty in all 91 467 rows | → `Modification.xlsxInfo` (never set) |

**JSON is the primary source; xlsx supplies `ultActuliza`, the `Info`/`InfoLote`
notices, null-versus-zero for the five numeric fields above, and the 21 866 more
precise money values.** (An earlier comparison counted 501, because it compared
the two values rounded to 2 decimals and so missed every 3-decimal value whose
rounding equals the JSON value.) The remaining differences are xlsx export artefacts
(numbers re-formatted, long digit strings re-typed as floats, quotes stripped);
the full per-field count is in Appendix A.

### 3.2 Entities and NIFs

* **NIF `-` is a placeholder** for entities without a Portuguese NIF: 39
  authority, 240 783 supplier, 169 763 invited, 174 723 bidder (`--<name>`)
  occurrences, and 103 648 registry rows.
* Non-canonical NIFs: whitespace (`"508669685      "`, tab), spaces or dots
  inside (`502 544 180`, `500.965.633`), suffixes (`507857542_1`,
  `808377632B01`, `500239037a`, `503571083/PT500974357`), 8, 10 or 11 digits
  (foreign identifiers).
* **Rule — entity key:** strip, remove spaces and dots; if the result is 9
  digits it is the NIF and the key. Otherwise the key is `name:` + the name after
  HTML-entity decoding, NFKC, case folding and whitespace collapsing. When both
  are missing the occurrence links to the single sentinel entity `unidentified`.
  Raw NIF and raw name are always kept on the relationship.
* Measured outcome: 271 910 entities — 137 744 keyed by NIF, 134 166 by name;
  30 NIF cleanings applied (`502 544 180` → `502544180`); 54 identifiers
  unresolvable as NIF (keyed by name); occurrences with neither NIF nor name:
  3 907 invited, 19 authority, 2 142 announcement rows.
* **Name variance per NIF is extreme**: 62 163 NIF-keyed entities have more
  than one raw name; 647 190 raw name variants in total (all kept in
  `Entity.names`). `504615947` has 617 normalised variants; some variants are
  other companies or consortia typed under one NIF. `Entity.name` is the most
  frequent raw variant; ties break on the earliest occurrence.
* Name-keyed entities are ambiguous by construction: 466 name keys occur with
  more than one country code. They are not merged further.
* HTML entities occur in raw names (`&amp;`): 183 782 bidder, 1 867 supplier,
  22 authority occurrences. 456 supplier names contain their own NIF.
* The same entity occurs twice in one contract's `adjudicatarios` in 3 cases
  after key normalisation (1 149 before NIF cleaning); each occurrence keeps its
  own `AWARDED_TO` relationship with its `position`.
* Registry (`entidades`): one row per (NIF, name); 3 NIFs have two rows; the
  `-` rows are distinct foreign entities. Its aggregates are kept as published:
  for single-row NIFs they differ from a recount over the contract files in
  36 080 (`numContratos`), 32 364 (`totAdjudicatario`) and 4 554
  (`totAdjudicante`) of 110 456 cases.
* Coverage: 104 459 of the 110 879 distinct contract NIFs appear in the
  registry; the 6 420 missing are almost all bidders only (6 409).

### 3.3 Multi-valued fields

| Field | Encoding | Measured |
|---|---|---|
| `adjudicante[]`, `adjudicatarios[]` | objects | 1 authority in 2 308 227 contracts, several in 1 122; `adjudicatarios` null in 2 064 |
| `concorrentes[]` | string `<NIF>-<name>`; `--<name>` when no NIF | 3 512 384 entries in 879 528 contracts; every entry parses; 36 with a non-9-digit NIF; the winners are all in the list in 806 160 of 879 528 contracts |
| `entidadesConvidadas[]` | objects `NIPCEntidade`, `Entidade`, `AliasPais`, `Pais` | 3 787 910 entries in 477 802 contracts |
| `CPV[]` | objects; `cpvID` `NNNNNNNN-D` | 2 352 982 entries, all well-formed; 7 676 codes; 3 515 occurrences repeat a code already listed in the same record; the `cpvValor` sum equals `precoContratual` in 2 229 768 of 2 309 069 contracts |
| `localExecucao[]` | `Country, District, Municipality` | depth 3: 2 357 407, depth 2: 107 984, depth 1: 213 642; never more than 3 parts |
| `NUTs[]` | `<code> - <name>` | 917 580 entries, all parse, codes of 5 characters |
| `Lotes[]` | **one element per lot × award criterion** | 2 937 880 rows → 2 787 819 lots; lot fields never conflict within a lot; 82 604 lots have `numLot` null |
| `tipoContrato[]` | strings | 1 type in 2 287 216 contracts, null in 139 |
| `justifNReducEscrContrato[]` | strings | 727 231 entries, 19 values |
| announcements `tiposContrato[]` | strings, one per lot, repeated | 514 966 entries, 1–4 distinct per announcement |
| announcements `CPVs[]` | `<cpvId> - <description>` | 279 272 entries, all parse |
| announcements `Lotes[]` | one element per lot × criterion | 1 008 642 rows → 691 691 lots; 28 lots have conflicting lot fields across their criterion rows |
| announcements `anuncioAnterior[]` | objects | 9 607 links, 9 604 resolve to a published announcement |
| `modifEntidadesSubcontrat[]` | objects `NIPCEntidade`, `Entidade` | 16 437 entries; 632 without a 9-digit NIF |

### 3.4 Keys and cross-file links

| Link | Key | Result |
|---|---|---|
| Contract → Announcement | `Contract.IDAnuncio` = `Announcement.IDAnuncio` | 274 710 contracts carry an id; 272 786 resolve; 1 924 rows (1 646 ids) do not |
| Contract → Announcement (alternatives) | `idINCM` / `nAnuncio` | 164 492 of 166 135 / 155 663 of 157 295 resolve; **not keys** (`IdIncm` repeats with different content in 8 127 rows, `nAnuncio` up to 44 rows) |
| Modification → Contract | `idcontrato` | 91 467 of 91 467 resolve |
| Announcement → previous announcement | `antIDAnuncio` | 9 604 of 9 607 resolve |
| Contract → Procedure | `idprocedimento` | 1 950 290 procedures; 92 785 have several contracts; `tipoprocedimento`, `numAcordoQuadro` never differ within a procedure; `concorrentes` differs in 15 and `IDAnuncio` in 23 contract pairs; the authority differs in 67 709 pairs (keep both at contract level) |
| Contract → Framework agreement | `numAcordoQuadro` | 276 267 contracts, 2 994 numbers; 1 number has 2 descriptions; 1 245 numbers are used by several authorities; the number equals an `idprocedimento` in 1 661 and an `idcontrato` in 454 cases — not linked, since no field states the relation |
| Registry → Entity | `nifEntidade` | rule § 3.2 |

* **Announcement duplicates:** 75 `IDAnuncio` values occur in 242 rows, always
  within one file. They differ only in `nifEntidade`/`designacaoEntidade` (one
  row per co-publishing authority), `tiposContrato` (25), `CPVs` (5) and
  `PecasProcedimento` (59). Rule: one `Announcement`, one `PUBLISHED_BY` per
  row carrying the row's variable fields; contract types and CPVs are the union. Their `Lotes` arrays are identical, so lots and criteria are taken once.

### 3.5 Values

* Money: JSON numbers in euros. `precoContratual` ranges −10 566 000 to
  1 661 362 811.55 with 215 negative and 6 801 zero values; `precoBaseProcedimento`
  60 negative; `PrecoTotalEfetivo` 63 negative; `precoEstimadoProc` 32 negative
  and 2 011 values with more than 2 decimals. Stored as `Float64` as published
  (after § 3.1). Negative values are kept.
* Announcement `PrecoBase` is a string: a decimal with `.` in 256 266 rows,
  `Inexistente` in 14 108 rows (→ `basePrice` absent, `basePriceRaw` kept).
* Dates: `dataFechoContrato` has 2 values in 1926; `dataPublicacao` starts
  2008-10-09. Kept as published.
* Code tables are free text with near-duplicates: `criterioLote` has 39 725
  values (`Preço`, `preço`, `PREÇO`, `Preço `); `CausasAlteraPrazo` uses many
  "not applicable" spellings (`.`, `-`, `NA`, `N/A`, `Não aplicável`). Kept
  verbatim; no value is merged.
* Location pseudo-values: districts `Distrito não determinado`,
  `Portugal Continental`, `Consulado situados no estrangeiro`; municipality
  `Todos`. Municipality names repeat across districts (`Lagoa`, `Calheta`), so
  a municipality is keyed by country, district and name. **The data has no
  parish level.** 147 country names occur; 105 resolve to an ISO 3166 alpha-3
  code through the (code, name) pairs present in `entidadesConvidadas` and the
  registry; 42 do not (for example `Timor Leste`, `Suiça`) and are keyed by name.
* NUTS: 369 codes observed (2–5 characters, Portuguese and foreign);
  `PT111` has two names (`Minho-Lima`, `Alto Minho`, kept in `names`);
  313 ancestor codes are implied by prefix and have no name in the data.
* CPV: 7 756 codes observed (contracts and announcements), one description each.
  The hierarchy is derived from the code: the parent zeroes the last
  significant digit (`45232400` → `45232000` → `45230000` → `45200000` →
  `45000000`). 134 ancestors are not observed; they get `observed = false`,
  no description and no check digit.

## 4. Field-to-model mapping

Every source field maps to a node, a relationship or a property. The table is
generated by `scripts/mapping.py`, which fails when a profiled field has no
mapping; it lists 151 mapped fields. For a nested field `a[].b`, *Rows present*
counts element occurrences. *empty* counts empty strings or empty lists.

Every record node also carries `sourceFile` and `sourceRow` (0-based element
index in the JSON array); `PUBLISHED_BY` carries them per announcement row.

### 4.1 Contracts

| Source field | Graph type | Rows present | null | empty | distinct | Maps to |
|---|---|---:|---:|---:|---:|---|
| `idcontrato` | String | 2309350 | 0 | 0 | 2309350 | `Contract.contractId` (UNIQUE) |
| `nAnuncio` | String | 2309350 | 0 | 2034655 | 157295 | `Contract.announcementNumber` (raw) |
| `TipoAnuncio` | String | 2309350 | 0 | 2034640 | 5 | `(Contract)-[:OF_ANNOUNCEMENT_ACT_TYPE]->(AnnouncementActType)` |
| `idINCM` | String | 2309350 | 0 | 2034640 | 166135 | `Contract.incmId` (raw) |
| `tipoContrato` | List | 2309350 | 139 | 0 |  | `(Contract)-[:OF_CONTRACT_TYPE {position}]->(ContractType)` |
| `idprocedimento` | String | 2309350 | 0 | 0 | 1950290 | `(Contract)-[:IN_PROCEDURE]->(Procedure {procedureId})` |
| `tipoprocedimento` | String | 2309350 | 0 | 5 | 21 | `(Procedure)-[:OF_PROCEDURE_TYPE]->(ProcedureType {name})` |
| `objectoContrato` | String | 2309350 | 0 | 0 | 1722923 | `Contract.object` |
| `descContrato` | String | 2309350 | 0 | 117 | 1744864 | `Contract.description` |
| `adjudicante` | List | 2309350 | 1 | 0 |  | `(Contract)-[:AWARDED_BY {position}]->(Entity)` |
| `adjudicante[].nifEntContrato` | String | 2313882 | 0 | 0 | 11237 | `AWARDED_BY.rawNif`; cleaned → `Entity.nif` (UNIQUE `Entity.key`) |
| `adjudicante[].descEntContrato` | String | 2313882 | 19 | 0 | 11150 | `AWARDED_BY.rawName`; `Entity.names` (all variants), `Entity.name` |
| `adjudicante[].codPaisEntContrato` | String | 2313882 | 676 | 0 | 4 | `AWARDED_BY.countryCode`; `(Entity)-[:IN_COUNTRY {occurrences}]->(Country)` |
| `adjudicante[].NUTsCod` | String | 2313882 | 99750 | 0 | 74 | `AWARDED_BY.nutsCode`; `(Entity)-[:LOCATED_IN {occurrences}]->(NutsRegion)` |
| `adjudicante[].NUTsDesc` | String | 2313882 | 99750 | 0 | 51 | `AWARDED_BY.nutsName`; `NutsRegion.names` |
| `adjudicante[].adjudicatarioPME` | Boolean | 2313882 | 2313882 | 0 | 0 | `AWARDED_BY.sme` (`Sim` → true) |
| `adjudicante[].tipoEntidade` | String | 2313882 | 1962511 | 0 | 19 | `AWARDED_BY.entityType`; `(Entity)-[:OF_ENTITY_TYPE {occurrences}]->(EntityType)` |
| `adjudicante[].atividadeEntidade` | String | 2313882 | 2067999 | 0 | 10 | `AWARDED_BY.activity`; `(Entity)-[:IN_ACTIVITY {occurrences}]->(Activity)` |
| `adjudicatarios` | List | 2309350 | 2064 | 0 |  | `(Contract)-[:AWARDED_TO {position}]->(Entity)` |
| `adjudicatarios[].nifEntContrato` | String | 2351518 | 0 | 0 | 95678 | `AWARDED_TO.rawNif`; cleaned → `Entity.nif` (UNIQUE `Entity.key`) |
| `adjudicatarios[].descEntContrato` | String | 2351518 | 0 | 0 | 485648 | `AWARDED_TO.rawName`; `Entity.names` (all variants), `Entity.name` |
| `adjudicatarios[].codPaisEntContrato` | String | 2351518 | 7808 | 0 | 128 | `AWARDED_TO.countryCode`; `(Entity)-[:IN_COUNTRY {occurrences}]->(Country)` |
| `adjudicatarios[].NUTsCod` | String | 2351518 | 806758 | 0 | 225 | `AWARDED_TO.nutsCode`; `(Entity)-[:LOCATED_IN {occurrences}]->(NutsRegion)` |
| `adjudicatarios[].NUTsDesc` | String | 2351518 | 806758 | 0 | 203 | `AWARDED_TO.nutsName`; `NutsRegion.names` |
| `adjudicatarios[].adjudicatarioPME` | Boolean | 2351518 | 1749360 | 0 | 1 | `AWARDED_TO.sme` (`Sim` → true) |
| `adjudicatarios[].tipoEntidade` | String | 2351518 | 2348087 | 0 | 16 | `AWARDED_TO.entityType`; `(Entity)-[:OF_ENTITY_TYPE {occurrences}]->(EntityType)` |
| `adjudicatarios[].atividadeEntidade` | String | 2351518 | 2348442 | 0 | 10 | `AWARDED_TO.activity`; `(Entity)-[:IN_ACTIVITY {occurrences}]->(Activity)` |
| `dataPublicacao` | Date | 2309350 | 0 | 0 | 5324 | `Contract.publicationDate` |
| `dataCelebracaoContrato` | Date | 2309350 | 0 | 42167 | 5433 | `Contract.signingDate` |
| `precoContratual` | Float64 | 2309350 | 0 | 0 | 801629 | `Contract.price` |
| `CPV` | List | 2309350 | 281 | 0 |  | `(Contract)-[:CLASSIFIED_AS {position}]->(CPV)` |
| `prazoExecucao` | Int64 | 2309350 | 0 | 0 | 2253 | `Contract.executionDays` |
| `localExecucao` | List | 2309350 | 40266 | 0 |  | `(Contract)-[:EXECUTED_IN {position, raw}]->(Country|District|Municipality)` |
| `fundamentacao` | String | 2309350 | 0 | 42082 | 287 | `(Contract)-[:GROUNDED_ON]->(LegalGround {text})` |
| `ProcedimentoCentralizado` | Boolean | 2309350 | 0 | 0 | 2 | `Contract.centralised` |
| `numAcordoQuadro` | String | 2309350 | 0 | 2033083 | 2994 | `(Contract)-[:UNDER_FRAMEWORK]->(FrameworkAgreement {number})` |
| `DescrAcordoQuadro` | String | 2309350 | 0 | 2033083 | 2785 | `FrameworkAgreement.descriptions` (list); raw on `UNDER_FRAMEWORK.rawDescription` |
| `precoBaseProcedimento` | Float64 | 2309350 | 0 | 0 | 522366 | `Contract.basePrice` |
| `dataDecisaoAdjudicacao` | Date | 2309350 | 0 | 44992 | 5697 | `Contract.awardDecisionDate` |
| `dataFechoContrato` | Date | 2309350 | 0 | 1537992 | 5459 | `Contract.closeDate` |
| `PrecoTotalEfetivo` | Float64 | 2309350 | 0 | 0 | 384804 | `Contract.effectivePrice` |
| `regime` | String | 2309350 | 0 | 54 | 66 | `(Contract)-[:UNDER_REGIME]->(LegalRegime {text})` |
| `justifNReducEscrContrato` | List | 2309350 | 1586214 | 0 |  | `(Contract)-[:WAIVES_WRITTEN_CONTRACT {position}]->(WrittenContractWaiver)` |
| `tipoFimContrato` | String | 2309350 | 0 | 1534585 | 6 | `(Contract)-[:ENDED_BY]->(EndReason {text})` |
| `CritMateriais` | Boolean | 2309350 | 0 | 0 | 2 | `Contract.materialCriteria` |
| `concorrentes` | List | 2309350 | 1429822 | 0 |  | `(Contract)-[:HAD_BIDDER {position}]->(Entity)` |
| `linkPecasProc` | String | 2309350 | 0 | 1656473 | 439610 | `Contract.piecesUrl` |
| `Observacoes` | String | 2309350 | 0 | 2181296 | 40006 | `Contract.observations` |
| `ContratEcologico` | Boolean | 2309350 | 0 | 0 | 2 | `Contract.green` |
| `Ano` | Int64 | 2309350 | 0 | 0 | 15 | `Contract.year` |
| `fundamentAjusteDireto` | String | 2309350 | 0 | 1553534 | 2 | `(Contract)-[:HAS_DIRECT_AWARD_REASON]->(DirectAwardReason {text})` |
| `NUTs` | List | 2309350 | 1617866 | 0 |  | `(Contract)-[:IN_NUTS {position, raw}]->(NutsRegion)` |
| `Lotes` | List | 2309350 | 1 | 0 |  | `(Contract)-[:HAS_LOT]->(Lot)-[:HAS_CRITERION {position}]->(AwardCriterion)` |
| `Lotes[].criterioLote` | String | 2937880 | 1579924 | 145 | 39725 | `AwardCriterion.name` |
| `Lotes[].criterioAdjudicacaoPonderacao` | Float64 | 2937880 | 0 | 0 | 102 | `AwardCriterion.weight` |
| `Lotes[].numLot` | String | 2937880 | 86482 | 0 | 3500 | `Lot.number`; `Lot.lotKey` = `<contractId>#<numLot>` (UNIQUE) |
| `Lotes[].designacaoLote` | String | 2937880 | 1936798 | 1 | 319503 | `Lot.designation` |
| `Lotes[].descricaoLote` | String | 2937880 | 2765101 | 217 | 92567 | `Lot.description` |
| `Lotes[].criterioAdjudicacaoTipo` | String | 2937880 | 923383 | 0 | 4 | `(AwardCriterion)-[:OF_CRITERION_TYPE]->(AwardCriterionType)` |
| `Lotes[].criterioAdjudicacaoTipoFator` | String | 2937880 | 923450 | 0 | 11 | `(AwardCriterion)-[:OF_FACTOR_TYPE]->(AwardFactorType)` |
| `Lotes[].criterioAdjudicacaoFator` | String | 2937880 | 2050742 | 0 | 1 | `(AwardCriterion)-[:WEIGHTED_BY]->(WeightingMethod)` |
| `Lotes[].NumPropostas` | Int64 | 2937880 | 0 | 0 | 58 | `Lot.bidCount` |
| `compraConjunta` | Boolean | 2309350 | 0 | 0 | 2 | `Contract.jointPurchase` |
| `TipoMEC` | String | 2309350 | 0 | 2301742 | 10 | `(Contract)-[:UNDER_SPECIAL_MEASURE]->(SpecialMeasure {text})` |
| `entidadesConvidadas` | List | 2309350 | 1831548 | 0 |  | `(Contract)-[:INVITED {position}]->(Entity)` |
| `CausasAlteraPrazo` | String | 2309350 | 0 | 2150028 | 55646 | `Contract.deadlineChangeCauses` |
| `CausasAlteraPreco` | String | 2309350 | 0 | 2057556 | 95260 | `Contract.priceChangeCauses` |
| `IDAnuncio` | String | 2309350 | 0 | 2034640 | 167445 | `Contract.announcementId` (raw); `(Contract)-[:ANNOUNCED_IN]->(Announcement)` |
| `estadoContrato` | String | 2309350 | 0 | 2307916 | 2 | `(Contract)-[:HAS_STATUS]->(ContractStatus {name})` |
| `precoEstimadoProc` | Float64 | 2309350 | 0 | 0 | 118067 | `Contract.estimatedPrice` |
| `ocorrencias` | Boolean | 2309350 | 0 | 0 | 2 | `Contract.occurrences` |
| `localExecucao[]` | String | 2679033 | 0 | 0 | 480 | split on `,` into `Country.namePt` / `District.name` / `Municipality.name`; raw on `EXECUTED_IN.raw` |
| `tipoContrato[]` | String | 2331615 | 0 | 0 | 8 | `ContractType.name` (UNIQUE) |
| `CPV[].cpvID` | String | 2352982 | 0 | 0 | 7676 | `CPV.cpvId`; first 8 digits = `CPV.code` (UNIQUE) |
| `CPV[].cpvdescricao` | String | 2352982 | 0 | 0 | 7675 | `CPV.description` |
| `CPV[].cpvValor` | Float64 | 2352982 | 0 | 0 | 786474 | `CLASSIFIED_AS.value` |
| `CPV[].CPVObjeto` | String | 2352982 | 0 | 0 | 2 | `CLASSIFIED_AS.objectRole` |
| `entidadesConvidadas[].NIPCEntidade` | String | 3787910 | 0 | 0 | 78676 | `INVITED.rawNif`; `Entity.nif` |
| `entidadesConvidadas[].Entidade` | String | 3787910 | 3907 | 0 | 112192 | `INVITED.rawName`; `Entity.names` |
| `entidadesConvidadas[].AliasPais` | String | 3787910 | 3923 | 0 | 85 | `INVITED.countryCode`; `(Entity)-[:IN_COUNTRY]->(Country {iso3})` |
| `entidadesConvidadas[].Pais` | String | 3787910 | 3908 | 0 | 89 | `INVITED.countryName`; `Country.namePt` |
| `concorrentes[]` | String | 3512384 | 0 | 0 | 285698 | split `<NIF>-<name>` → `HAD_BIDDER.raw`, `.rawNif`, `.rawName`; `Entity` |
| `justifNReducEscrContrato[]` | String | 727231 | 0 | 0 | 19 | `WrittenContractWaiver.text` (UNIQUE) |
| `NUTs[]` | String | 917580 | 0 | 0 | 262 | split `<code> - <name>` → `NutsRegion.code`, `NutsRegion.names` |
| `ultActuliza` (xlsx) | Date | 2309350 non-empty | | | | `Contract.lastUpdated` (xlsx only) |
| `Info` (xlsx) | String | 1837 non-empty | | | | `Contract.xlsxInfo` (xlsx only; truncation notice) |

### 4.2 Announcements

| Source field | Graph type | Rows present | null | empty | distinct | Maps to |
|---|---|---:|---:|---:|---:|---|
| `nAnuncio` | String | 270374 | 0 | 0 | 231701 | `Announcement.number` |
| `IdIncm` | String | 270374 | 0 | 0 | 262247 | `Announcement.incmId` |
| `dataPublicacao` | Date | 270374 | 0 | 0 | 3765 | `Announcement.publicationDate` |
| `nifEntidade` | String | 270374 | 0 | 2142 | 4348 | `PUBLISHED_BY.rawNif`; `Entity.nif` |
| `designacaoEntidade` | String | 270374 | 0 | 2142 | 4343 | `PUBLISHED_BY.rawName`; `Entity.names` |
| `descricaoAnuncio` | String | 270374 | 0 | 126 | 212119 | `Announcement.description` |
| `url` | String | 270374 | 0 | 3 | 263436 | `Announcement.drUrl` |
| `numDR` | String | 270374 | 0 | 0 | 287 | `Announcement.drNumber` (raw) |
| `serie` | String | 270374 | 0 | 52 | 6 | `Announcement.drSeries` (raw) |
| `tipoActo` | String | 270374 | 0 | 0 | 5 | `(Announcement)-[:OF_ACT_TYPE]->(AnnouncementActType)` |
| `tiposContrato` | List | 270374 | 26214 | 0 |  | `(Announcement)-[:OF_CONTRACT_TYPE {multiplicity}]->(ContractType)`; raw list on `PUBLISHED_BY.contractTypesRaw` |
| `tiposContrato[]` | String | 514966 | 0 | 0 | 8 | `ContractType.name` |
| `PrecoBase` | String | 270374 | 0 | 0 | 109760 | `Announcement.basePriceRaw`; numeric → `Announcement.basePrice` (Float64) |
| `CPVs` | List | 270374 | 9877 | 0 |  | `(Announcement)-[:CLASSIFIED_AS {position, raw}]->(CPV)`; raw list on `PUBLISHED_BY.cpvsRaw` |
| `CPVs[]` | String | 279272 | 0 | 0 | 5478 | split `<cpvId> - <description>` → `CPV.cpvId`, `CPV.description` |
| `modeloAnuncio` | String | 270374 | 0 | 0 | 17 | `(Announcement)-[:OF_MODEL]->(AnnouncementModel)` |
| `Ano` | Int64 | 270374 | 0 | 0 | 15 | `Announcement.year` |
| `CriterAmbient` | Boolean | 270374 | 0 | 0 | 2 | `Announcement.environmentalCriteria` |
| `PrazoPropostas` | Int64 | 270374 | 0 | 0 | 309 | `Announcement.proposalDays` |
| `PecasProcedimento` | String | 270374 | 0 | 103610 | 143842 | `PUBLISHED_BY.piecesUrl` (varies per co-publisher row) |
| `DataLimitePropostas` | Date | 270374 | 0 | 19536 | 5547 | `Announcement.proposalDeadline` |
| `Lotes` | List | 270374 | 32061 | 0 |  | `(Announcement)-[:HAS_LOT]->(AnnouncementLot)-[:HAS_CRITERION {position}]->(AwardCriterion)` |
| `Lotes[].numLot` | String | 1008642 | 0 | 0 | 1883 | `AnnouncementLot.number`; `lotKey` = `<IDAnuncio>#<numLot>` (UNIQUE) |
| `Lotes[].designacaoLote` | String | 1008642 | 269836 | 3 | 179942 | `AnnouncementLot.designation` |
| `Lotes[].descricaoLote` | String | 1008642 | 982559 | 248 | 19049 | `AnnouncementLot.description` |
| `Lotes[].cpvAliasId` | String | 1008642 | 270008 | 0 | 3899 | `(AnnouncementLot)-[:CLASSIFIED_AS]->(CPV)` |
| `Lotes[].cpvDescription` | String | 1008642 | 270008 | 0 | 3899 | `CPV.description` |
| `Lotes[].valorBaseLote` | Float64 | 1008642 | 0 | 0 | 213996 | `AnnouncementLot.baseValue` |
| `Lotes[].criterioLote` | String | 1008642 | 484288 | 3 | 17881 | `AwardCriterion.name` |
| `Lotes[].criterioLotePercentagem` | Float64 | 1008642 | 0 | 0 | 101 | `AwardCriterion.weight` |
| `Lotes[].criterioAquisicaoTipo` | String | 1008642 | 300415 | 0 | 4 | `(AwardCriterion)-[:OF_CRITERION_TYPE]->(AwardCriterionType)` |
| `Lotes[].criterioAquisicaoTipoFator` | String | 1008642 | 486303 | 0 | 7 | `(AwardCriterion)-[:OF_FACTOR_TYPE]->(AwardFactorType)` |
| `Lotes[].criterioAquisicaoPonderacao` | String | 1008642 | 692047 | 0 | 1 | `(AwardCriterion)-[:WEIGHTED_BY]->(WeightingMethod)` |
| `AcordoQuadro` | Boolean | 270374 | 0 | 0 | 2 | `Announcement.frameworkAgreement` |
| `sistemaAquisicaoDinamico` | Boolean | 270374 | 0 | 0 | 2 | `Announcement.dynamicPurchasingSystem` |
| `anuncioAnterior` | List | 270374 | 260767 | 0 |  | `(Announcement)-[:PRECEDED_BY {position}]->(Announcement)` |
| `IDAnuncio` | String | 270374 | 0 | 0 | 270207 | `Announcement.announcementId` (UNIQUE) |
| `anuncioAnterior[].antIDAnuncio` | String | 9607 | 0 | 0 | 9607 | `PRECEDED_BY` target; unresolved ids in `Announcement.unresolvedPreviousIds` |
| `anuncioAnterior[].antNAnuncio` | String | 9607 | 0 | 0 | 9569 | `PRECEDED_BY.number` |
| `anuncioAnterior[].antIdIncm` | String | 9607 | 0 | 0 | 9569 | `PRECEDED_BY.incmId` |
| `anuncioAnterior[].antDataPublicacao` | Date | 9607 | 0 | 0 | 676 | `PRECEDED_BY.publicationDate` |
| `anuncioAnterior[].antTipoActo` | String | 9607 | 0 | 0 | 4 | `PRECEDED_BY.actType` |
| `InfoLote` (xlsx) | String | 664 non-empty | | | | `Announcement.xlsxInfo` (xlsx only; truncation notice) |

### 4.3 Modifications

| Source field | Graph type | Rows present | null | empty | distinct | Maps to |
|---|---|---:|---:|---:|---:|---|
| `idcontrato` | String | 91467 | 0 | 0 | 62495 | `(Contract)-[:MODIFIED_BY]->(Modification)`; `Modification.contractId` |
| `modifContratoFundamento` | String | 91467 | 0 | 0 | 51 | `(Modification)-[:HAS_MODIFICATION_GROUND]->(ModificationGround)` |
| `modifContratoTipoAto` | String | 91467 | 0 | 0 | 4 | `(Modification)-[:OF_ACT_TYPE]->(ModificationActType)` |
| `modifContratoData` | Date | 91467 | 0 | 3 | 4120 | `Modification.date` (from `dd/mm/yyyy 00:00:00`) |
| `modifContratoPrecoAlterado` | Float64 | 91467 | 0 | 0 | 68334 | `Modification.newPrice` |
| `modifPrazoExecucao` | Int64 | 91467 | 0 | 0 | 1794 | `Modification.newExecutionDays` (digit string) |
| `modifDataPublicacao` | Date | 91467 | 0 | 0 | 3407 | `Modification.publicationDate` |
| `Ano` | Int64 | 91467 | 0 | 0 | 15 | `Modification.year` |
| `modifEntidadesSubcontrat` | List | 91467 | 90918 | 0 |  | `(Modification)-[:SUBCONTRACTED_TO {position}]->(Entity)` |
| `modifJustNContratEscrito` | String | 91467 | 0 | 86320 | 19 | `(Modification)-[:WAIVES_WRITTEN_CONTRACT]->(WrittenContractWaiver)` |
| `modifEntidadesSubcontrat[].NIPCEntidade` | String | 16437 | 0 | 0 | 953 | `SUBCONTRACTED_TO.rawNif`; `Entity.nif` |
| `modifEntidadesSubcontrat[].Entidade` | String | 16437 | 0 | 0 | 1368 | `SUBCONTRACTED_TO.rawName`; `Entity.names` |
| `Info` (xlsx) | String | 0 non-empty | | | | `Modification.xlsxInfo` (xlsx only; empty in every row) |

### 4.4 Entities (registry)

| Source field | Graph type | Rows present | null | empty | distinct | Maps to |
|---|---|---:|---:|---:|---:|---|
| `nifEntidade` | String | 218667 | 0 | 0 | 115019 | `RegistryEntry.rawNif`; `(RegistryEntry)-[:DESCRIBES]->(Entity)` |
| `desigEntidade` | String | 218667 | 0 | 0 | 216358 | `RegistryEntry.name`; `Entity.names` |
| `numContratos` | Int64 | 218667 | 0 | 0 | 1513 | `RegistryEntry.contractCount` |
| `totAdjudicatario` | Int64 | 218667 | 0 | 0 | 957 | `RegistryEntry.supplierContractCount` |
| `totValorContratIni` | Float64 | 218667 | 0 | 0 | 117644 | `RegistryEntry.supplierInitialValue` |
| `totAdjudicante` | Int64 | 218667 | 0 | 0 | 1104 | `RegistryEntry.authorityContractCount` |
| `totAdjudicanteValorContratIni` | Float64 | 218667 | 0 | 0 | 11910 | `RegistryEntry.authorityInitialValue` |
| `descPais` | String | 218667 | 0 | 2748 | 132 | `RegistryEntry.countryName`; `Country.namePt` |
| `AliasPais` | String | 218667 | 0 | 2748 | 132 | `(RegistryEntry)-[:IN_COUNTRY]->(Country {iso3})` |


## 5. Graph model

### 5.1 Design

* **One node per source record** (`Contract`, `Announcement`, `Modification`,
  `RegistryEntry`) and per sub-record (`Lot`, `AnnouncementLot`,
  `AwardCriterion`), so every row stays addressable with its provenance.
* **One node per code value** (procedure type, CPV, NUTS, location, legal
  ground, …), so classifications are traversed, grouped and walked as
  hierarchies (`CPV`, `NutsRegion`, `Country`/`District`/`Municipality`).
* **One `Entity` label for every party**; the role is the relationship type.
  An entity that is authority, supplier and bidder (3 019 NIFs are both
  authority and supplier) is one node, so multi-hop questions
  (authority → contract → supplier → other contracts) need no join on keys.
* **Per-occurrence raw values live on the role relationship** (raw NIF, raw
  name, NUTS, country, SME flag, entity type). `Entity` keeps the union of raw
  names in `names`.
* **Keys are single properties**: GoGraph constraints are single-property
  (`UNIQUE`, `NOT NULL`, `IS :: <TYPE>`; composite and relationship constraints
  are rejected, see `docs/audit-constraint-readiness-2026-07-13.md`). Composite
  natural keys are concatenated strings.
* Property kinds are the GoGraph kinds (`graph/lpg/property.go`): `String`,
  `Int64`, `Float64`, `Boolean`, `List`, openCypher `Date` (`PropTemporal`).
  An absent source value is an absent property, never an empty string.

### 5.2 Node labels

| Label | Key property (UNIQUE) | Other properties | Nodes |
|---|---|---|---:|
| `Contract` | `contractId` | `announcementNumber`, `announcementId`, `incmId`, `object`, `description`, `publicationDate`, `signingDate`, `awardDecisionDate`, `closeDate`, `lastUpdated` (Date); `price`, `basePrice`, `effectivePrice`, `estimatedPrice` (Float64); `executionDays`, `year` (Int64); `centralised`, `materialCriteria`, `green`, `jointPurchase`, `occurrences` (Boolean); `piecesUrl`, `observations`, `deadlineChangeCauses`, `priceChangeCauses`, `xlsxInfo`, `sourceFile` (String); `sourceRow` (Int64) | 2 309 350 |
| `Procedure` | `procedureId` | — | 1 950 290 |
| `Lot` | `lotKey` = `<contractId>#<numLot>` | `number`, `designation`, `description` (String); `bidCount` (Int64) | 2 787 819 |
| `AwardCriterion` | `criterionKey` = `<parent lot node id>#<position>`, i.e. `Lot:<lotKey>#<position>` or `AnnouncementLot:<lotKey>#<position>` (contract and announcement ids share one numeric space, so `<lotKey>#<position>` alone collides: it merged 4 criteria in the 2012 files) | `name` (String), `weight` (Float64); announcement-lot criteria of the 28 conflicting lots also carry the row's `lotDesignation`, `lotDescription`, `lotCpv`, `lotBaseValue` | 3 945 999 |
| `Announcement` | `announcementId` | `number`, `incmId`, `description`, `drUrl`, `drNumber`, `drSeries`, `basePriceRaw`, `xlsxInfo`, `sourceFile` (String); `publicationDate`, `proposalDeadline` (Date); `basePrice` (Float64); `year`, `proposalDays`, `sourceRow` (Int64); `environmentalCriteria`, `frameworkAgreement`, `dynamicPurchasingSystem` (Boolean); `unresolvedPreviousIds` (List) | 270 207 |
| `AnnouncementLot` | `lotKey` = `<announcementId>#<numLot>` | `number`, `designation`, `description` (String); `baseValue` (Float64) | 691 691 |
| `Modification` | `modificationKey` = `<contractId>#<seq>` (`seq` = order by file year, then row) | `contractId`, `xlsxInfo`, `sourceFile` (String); `date`, `publicationDate` (Date); `newPrice` (Float64); `newExecutionDays`, `year`, `sourceRow` (Int64) | 91 467 |
| `RegistryEntry` | `registryRow` (Int64, row in `entidades.json`) | `rawNif`, `name`, `countryName` (String); `contractCount`, `supplierContractCount`, `authorityContractCount` (Int64); `supplierInitialValue`, `authorityInitialValue` (Float64) | 218 667 |
| `Entity` | `key` (9-digit NIF, `name:<normalised>`, or `unidentified`) | `nif` (String, NIF-keyed only), `name` (String), `names` (List of String) | 271 911 |
| `CPV` | `code` (8 digits) | `cpvId` (with check digit), `description` (String); `level` (Int64, significant digits); `observed` (Boolean) | 7 890 |
| `NutsRegion` | `code` | `names` (List); `level` (Int64, code length − 2) | 682 |
| `Country` | `key` (ISO alpha-3, else Portuguese name) | `iso3`, `namePt` (List of names seen) | 182 |
| `District` | `key` = `<country>\|<district>` | `name` | 23 |
| `Municipality` | `key` = `<country>\|<district>\|<municipality>` | `name` | 311 |
| `ProcedureType` | `name` | — | 21 |
| `ContractType` | `name` | — | 8 |
| `FrameworkAgreement` | `number` | `descriptions` (List) | 2 994 |
| `LegalGround` | `text` | — | 287 |
| `LegalRegime` | `text` | — | 66 |
| `WrittenContractWaiver` | `text` | — | 19 |
| `EndReason` | `text` | — | 6 |
| `SpecialMeasure` | `text` | — | 10 |
| `DirectAwardReason` | `text` | — | 2 |
| `ContractStatus` | `name` | — | 2 |
| `EntityType` | `name` | — | 19 |
| `Activity` | `name` | — | 10 |
| `AnnouncementActType` | `name` | — | 5 |
| `AnnouncementModel` | `name` | — | 17 |
| `ModificationGround` | `text` | — | 51 |
| `ModificationActType` | `name` | — | 4 |
| `AwardCriterionType` | `name` | — | 4 |
| `AwardFactorType` | `name` | — | 11 |
| `WeightingMethod` | `name` | — | 1 |
| **Total** | 33 labels | | **12 550 026** |

### 5.3 Relationship types

`position` is the 0-based index of the element in its source array.

| Type | From → To | Properties | Relationships |
|---|---|---|---:|
| `IN_PROCEDURE` | Contract → Procedure | — | 2 309 350 |
| `OF_PROCEDURE_TYPE` | Procedure → ProcedureType | — | 1 950 285 |
| `OF_CONTRACT_TYPE` | Contract → ContractType | `position` | 2 331 615 |
| `OF_CONTRACT_TYPE` | Announcement → ContractType | `multiplicity` | 248 622 |
| `OF_ANNOUNCEMENT_ACT_TYPE` | Contract → AnnouncementActType | — | 274 710 |
| `AWARDED_BY` | Contract → Entity | `position`, `rawNif`, `rawName`, `countryCode`, `nutsCode`, `nutsName`, `entityType`, `activity` | 2 313 882 |
| `AWARDED_TO` | Contract → Entity | same + `sme` (Boolean) | 2 351 518 |
| `HAD_BIDDER` | Contract → Entity | `position`, `raw`, `rawNif`, `rawName` | 3 512 384 |
| `INVITED` | Contract → Entity | `position`, `rawNif`, `rawName`, `countryCode`, `countryName` | 3 787 910 |
| `PUBLISHED_BY` | Announcement → Entity | `rawNif`, `rawName`, `piecesUrl`, `contractTypesRaw`, `cpvsRaw`, `sourceFile`, `sourceRow` | 270 374 |
| `SUBCONTRACTED_TO` | Modification → Entity | `position`, `rawNif`, `rawName` | 16 437 |
| `DESCRIBES` | RegistryEntry → Entity | — | 218 667 |
| `IN_COUNTRY` | Entity → Country | `occurrences` | 245 918 |
| `IN_COUNTRY` | RegistryEntry → Country | — | 215 919 |
| `LOCATED_IN` | Entity → NutsRegion | `occurrences` | 28 440 |
| `OF_ENTITY_TYPE` | Entity → EntityType | `occurrences` | 935 |
| `IN_ACTIVITY` | Entity → Activity | `occurrences` | 806 |
| `CLASSIFIED_AS` | Contract → CPV | `position`, `value`, `objectRole` | 2 352 982 |
| `CLASSIFIED_AS` | Announcement → CPV | `position`, `raw` | 279 109 |
| `CLASSIFIED_AS` | AnnouncementLot → CPV | — | 509 162 |
| `PARENT` | CPV → CPV | — | 7 845 |
| `PARENT` | NutsRegion → NutsRegion | — | 648 |
| `EXECUTED_IN` | Contract → Country / District / Municipality | `position`, `raw` | 2 679 033 |
| `PART_OF` | Municipality → District, District → Country | — | 334 |
| `IN_NUTS` | Contract → NutsRegion | `position`, `raw` | 917 580 |
| `UNDER_FRAMEWORK` | Contract → FrameworkAgreement | `rawDescription` | 276 267 |
| `GROUNDED_ON` | Contract → LegalGround | — | 2 267 268 |
| `UNDER_REGIME` | Contract → LegalRegime | — | 2 309 296 |
| `WAIVES_WRITTEN_CONTRACT` | Contract → WrittenContractWaiver | `position` | 727 231 |
| `WAIVES_WRITTEN_CONTRACT` | Modification → WrittenContractWaiver | — | 5 147 |
| `ENDED_BY` | Contract → EndReason | — | 774 765 |
| `UNDER_SPECIAL_MEASURE` | Contract → SpecialMeasure | — | 7 608 |
| `HAS_DIRECT_AWARD_REASON` | Contract → DirectAwardReason | — | 755 816 |
| `HAS_STATUS` | Contract → ContractStatus | — | 1 434 |
| `HAS_LOT` | Contract → Lot | — | 2 787 819 |
| `HAS_LOT` | Announcement → AnnouncementLot | — | 691 691 |
| `HAS_CRITERION` | Lot / AnnouncementLot → AwardCriterion | `position` | 3 945 999 |
| `OF_CRITERION_TYPE` | AwardCriterion → AwardCriterionType | — | 2 722 360 |
| `OF_FACTOR_TYPE` | AwardCriterion → AwardFactorType | — | 2 536 547 |
| `WEIGHTED_BY` | AwardCriterion → WeightingMethod | — | 1 203 558 |
| `ANNOUNCED_IN` | Contract → Announcement | — | 272 786 |
| `OF_ACT_TYPE` | Announcement → AnnouncementActType | — | 270 207 |
| `OF_MODEL` | Announcement → AnnouncementModel | — | 270 207 |
| `PRECEDED_BY` | Announcement → Announcement | `position`, `number`, `incmId`, `publicationDate`, `actType` | 9 604 |
| `MODIFIED_BY` | Contract → Modification | — | 91 467 |
| `HAS_MODIFICATION_GROUND` | Modification → ModificationGround | — | 91 467 |
| `OF_ACT_TYPE` | Modification → ModificationActType | — | 91 467 |
| **Total** | 39 types (47 rows: a type is listed once per endpoint pair) | | **48 934 476** |

`EXECUTED_IN` points at the deepest level present (depth 1 → `Country`,
2 → `District`, 3 → `Municipality`). Entity-level `IN_COUNTRY`, `LOCATED_IN`,
`OF_ENTITY_TYPE` and `IN_ACTIVITY` aggregate the per-occurrence values; the
per-occurrence values stay on the role relationship.

### 5.4 Constraints and indexes

| Kind | Target |
|---|---|
| `UNIQUE` (implies an index) | the key property of every label in § 5.2 |
| `NOT NULL` | `Contract.publicationDate`, `Contract.price`, `Contract.year`, `Announcement.publicationDate`, `Modification.publicationDate` (never empty in the data) |
| btree node index | `Contract.signingDate`, `Contract.publicationDate`, `Contract.price`, `Contract.year`, `Announcement.publicationDate`, `Modification.date`, `CPV.level`, `NutsRegion.level` |
| hash node index | `Entity.nif`, `Entity.name` |
| relationship-property index | `CLASSIFIED_AS.value` (rmp #2166) |

## 6. Measured fidelity of the mapping

| Check | Result |
|---|---|
| Source fields mapped | 151 of 151 (generated check, § 4) |
| Records loaded | 2 309 350 + 270 374 + 91 467 + 218 667 = every element of every JSON file; xlsx rows matched 1:1 |
| Unparsable values | 0 dates, 0 CPV codes, 0 NUTS entries, 0 `concorrentes` entries, 0 locations with more than 3 parts |
| Unresolved keys | 1 924 contract → announcement rows (1 646 ids; raw id kept in `Contract.announcementId`); 3 previous-announcement ids (kept in `unresolvedPreviousIds`); 0 modification → contract |
| Conflicting duplicates | 0 contracts; 75 announcement ids (rule § 3.4); 28 announcement lots (rule in `AwardCriterion`) |
| Entity resolution | 137 744 by NIF, 134 166 by name, 1 sentinel; 54 unresolvable NIFs; 466 name keys seen with several countries; 6 068 occurrences without NIF and name |
| Ambiguous splits | `concorrentes` split on the first `-`: the NIF part is 9 digits in 3 337 625 entries, empty (`--<name>`) in 174 723, other in 36; a NIF written with an internal `-` would move its suffix into the name (not detectable). `localExecucao` split on `,` gives at most 3 parts in every entry |
| Derived nodes without source description | 134 CPV ancestors, 313 NUTS ancestors, 42 countries without ISO code |
| Values not reproduced by normalisation | none: every normalised property has its raw value on the same element or a documented rule (§ 3) |

## 7. Synthetic sample for tests

No real record is committed. Tests and fixtures (#3299) use a **seeded,
deterministic generator of synthetic records** that writes the exact source
shapes: JSON arrays per year (`ContratosYYYY.json` inside `contratosYYYY.zip`,
`anunciosYYYY.json`, `modcontratsYYYY.json`, `entidades.json`) and, for the
xlsx-only fields, a matching xlsx sheet
(`bench/perf/tasks/portalbase/synth.go`). The tiny sample has 340 base
contracts a year over 3 years plus 19 planted contracts a year (1 077 in all),
and contains:

* every field of § 4 present at least once, with the same JSON types and
  null/empty forms;
* every quirk of § 3 at least once: NIF `-`, spaced, dotted and suffixed NIFs,
  `--<name>` bidders, `&amp;` in names, one NIF with several names, a repeated
  supplier in one contract, `localExecucao` of depth 1, 2 and 3 including
  `Lagoa` under two districts, a `PT111`-style NUTS code with two names, a CPV
  whose ancestors are not observed, a duplicated `IDAnuncio` with two
  publishers, lot × criterion rows (including a lot with conflicting fields and
  a `numLot` null), an unresolved `IDAnuncio`, an unresolved `antIDAnuncio`,
  `PrecoBase = "Inexistente"`, JSON `0` with xlsx empty, a 3-decimal xlsx price,
  a 1926 date, a negative price;
* the value distributions the question catalogue
  (`docs/benchmarks/portalbase-questions.md`) needs: the real procedure-type
  names, weighted towards direct award; prices across the 5 000, 75 000 and
  150 000 € thresholds up to 5 M€; base prices and effective prices that
  differ from the price (effective price set only on closed contracts);
  proposal periods of 9 days or fewer; publication after signing, sometimes by
  more than 30 days; announcements published before the contracts that cite
  them; bidder lists of 1 to 4 entries, some without the winner; invited lists
  with and without the winner; one name held by two NIFs; one
  `PRECEDED_BY` chain a year; suppliers that favour the authorities of their
  cluster;
* planted investigative scenarios, each the minimal set of contracts that
  makes its question return rows: natural persons (NIF prefixes `1` and `45`)
  with recurring similar awards; a burst of identical direct awards; a split
  across suppliers in one month; a rotating bidder cartel with a cover bidder
  and a subcontracted loser; an overrun above the base price without
  modification; an award decided the day after the proposal deadline; two
  isolated buyer–supplier markets;
* expected node and relationship counts computed by the generator, so
  ingestion tests assert exact volumes.

## 8. Reproduction

The measurements come from stdlib-only Python scripts run with `python3 -I`
under `/Volumes/DataAUX/datasets/portalbase/scripts/`: `download.sh` (sha1
check), `profile.py` (per-field profile), `analyse_contracts.py`,
`analyse_extra.py`, `analyse_others.py`, `ann_dups.py`, `xlsx_vs_json.py`,
`criteria_counts.py`, `volumes.py` (applies the rules of § 3 and counts § 5),
`mapping.py` (§ 4). They are inspection tools, not part of the module.

## 9. Benchmark scripts

The ingestion is implemented by the task family `bench/perf/tasks/portalbase`
and driven by the scripts in `bench/perf/scripts/portalbase/`: `ingest-3y.bench`
(reference: 2012–2014 plus the entity registry), `ingest.bench` (full
snapshot), `parse.bench` (full snapshot, no graph) and `ingest-tiny.bench`
(synthetic sample of § 7). The property `portalbase.years` selects the years of a
subset; links to records outside it follow the unresolved-link rules of § 3.4.
Measured figures belong to the run outputs, not to this document.

## Appendix A. xlsx versus JSON differences

Difference classes: `json_zero_xlsx_empty` — JSON `0`, xlsx empty;
`numeric_diff` — different number (xlsx has more decimals);
`float_repr` — same number, different text form (includes numeric-looking text
re-typed by Excel); `xlsx_control_char_escape` — `_xHHHH_` escapes;
`xlsx_coerced_to_number_or_date` — text turned into a number or date serial;
`json_leading_apostrophe`; `xlsx_quotes_stripped` — xlsx without `"`, plus
`dd/mm/yyyy` text that the comparison normalised on the JSON side only
(comparison artefact); `xlsx_truncated`; `other` — Excel re-typing of signed or
long digit strings (`160000000220242025` → `1.6000000022024198E+17`) and the 9
`ocorrencias` cells.

| Dataset | Field | Difference class | Cells |
|---|---|---|---:|
| entities | `desigEntidade` | float_repr | 2 |
| entities | `desigEntidade` | json_leading_apostrophe | 1 |
| entities | `desigEntidade` | xlsx_control_char_escape | 3 |
| entities | `totAdjudicanteValorContratIni` | json_zero_xlsx_empty | 206477 |
| entities | `totValorContratIni` | json_zero_xlsx_empty | 8659 |
| announcements | `PrazoPropostas` | json_zero_xlsx_empty | 19536 |
| announcements | `PrecoBase` | float_repr | 205919 |
| announcements | `descricaoAnuncio` | float_repr | 3 |
| announcements | `descricaoAnuncio` | json_leading_apostrophe | 1199 |
| announcements | `descricaoAnuncio` | other | 1 |
| announcements | `descricaoAnuncio` | xlsx_coerced_to_number_or_date | 32 |
| announcements | `descricaoAnuncio` | xlsx_control_char_escape | 4223 |
| announcements | `descricaoAnuncio` | xlsx_quotes_stripped | 1 |
| announcements | `designacaoEntidade` | xlsx_quotes_stripped | 12 |
| announcements | `Lotes` | list element count differs (xlsx truncation) | 648 |
| contracts | `CausasAlteraPrazo` | float_repr | 3 |
| contracts | `CausasAlteraPrazo` | json_leading_apostrophe | 10 |
| contracts | `CausasAlteraPrazo` | xlsx_coerced_to_number_or_date | 3 |
| contracts | `CausasAlteraPrazo` | xlsx_control_char_escape | 244 |
| contracts | `CausasAlteraPrazo` | xlsx_quotes_stripped | 63 |
| contracts | `CausasAlteraPreco` | float_repr | 8 |
| contracts | `CausasAlteraPreco` | json_leading_apostrophe | 6 |
| contracts | `CausasAlteraPreco` | xlsx_coerced_to_number_or_date | 1 |
| contracts | `CausasAlteraPreco` | xlsx_control_char_escape | 166 |
| contracts | `CausasAlteraPreco` | xlsx_quotes_stripped | 1 |
| contracts | `DescrAcordoQuadro` | json_leading_apostrophe | 5 |
| contracts | `DescrAcordoQuadro` | xlsx_control_char_escape | 9131 |
| contracts | `Observacoes` | float_repr | 20 |
| contracts | `Observacoes` | json_leading_apostrophe | 118 |
| contracts | `Observacoes` | xlsx_coerced_to_number_or_date | 5 |
| contracts | `Observacoes` | xlsx_control_char_escape | 192 |
| contracts | `PrecoTotalEfetivo` | float_repr | 6 |
| contracts | `PrecoTotalEfetivo` | numeric_diff | 25 |
| contracts | `descContrato` | float_repr | 7957 |
| contracts | `descContrato` | json_leading_apostrophe | 20 |
| contracts | `descContrato` | other | 14 |
| contracts | `descContrato` | xlsx_coerced_to_number_or_date | 4009 |
| contracts | `descContrato` | xlsx_control_char_escape | 2074 |
| contracts | `descContrato` | xlsx_quotes_stripped | 804 |
| contracts | `objectoContrato` | float_repr | 162 |
| contracts | `objectoContrato` | json_leading_apostrophe | 20 |
| contracts | `objectoContrato` | other | 5 |
| contracts | `objectoContrato` | xlsx_coerced_to_number_or_date | 15 |
| contracts | `objectoContrato` | xlsx_control_char_escape | 5932 |
| contracts | `objectoContrato` | xlsx_quotes_stripped | 1 |
| contracts | `objectoContrato` | xlsx_truncated | 6 |
| contracts | `ocorrencias` | other | 9 |
| contracts | `precoBaseProcedimento` | float_repr | 30 |
| contracts | `precoBaseProcedimento` | json_zero_xlsx_empty | 30 |
| contracts | `precoBaseProcedimento` | numeric_diff | 476 |
| contracts | `precoEstimadoProc` | json_zero_xlsx_empty | 1913883 |
| contracts | `CPV` | list element count differs (xlsx truncation) | 3 |
| contracts | `Lotes` | list element count differs (xlsx truncation) | 55 |
| contracts | `entidadesConvidadas` | list element count differs (xlsx truncation) | 1148 |
