package chains

import "github.com/ethereum/go-ethereum/common"

// Asset definitions are compiled in deliberately: adding or changing an
// asset requires a rebuild + redeploy, never a runtime config change.
//
// All current assets are Ondo GM tokens (tokenized equities/ETFs): the
// shares-per-token multiplier comes from the Ondo GM API (primary) with
// the on-chain SyntheticSharesOracle getSValue(address) as fallback.
//
// Per-session Pyth feed ids ported from PoppieEulerBSC
// data/pyth-feed-ids-extended.json. Tier-A assets have all four sessions
// (PRE 04:00-09:30, REG 09:30-16:00, POST 16:00-20:00, ON 20:00-04:00 ET);
// tier-B assets (gmReg) are reg-only and intentionally go stale
// off-hours.

// gmExt builds a tier-A Ondo GM asset with all four Pyth session feeds
// and three Chainlink session feeds.
func gmExt(label string, address common.Address, reg, pre, post, on string, cl ChainlinkSessionFeeds) Asset {
	return Asset{
		Label:          label,
		Address:        address,
		Feeds:          SessionFeeds{Reg: reg, Pre: pre, Post: post, On: on},
		ChainlinkFeeds: cl,
		Multiplier:     Multiplier{Type: MultiplierOndoGM},
		PriceSource:    PriceSourceChainlink,
	}
}

// gmReg builds a tier-B Ondo GM asset with only the regular-session Pyth feed
// and optional Chainlink feeds.
func gmReg(label string, address common.Address, reg string, cl ChainlinkSessionFeeds) Asset {
	return Asset{
		Label:          label,
		Address:        address,
		Feeds:          SessionFeeds{Reg: reg},
		ChainlinkFeeds: cl,
		Multiplier:     Multiplier{Type: MultiplierOndoGM},
		PriceSource:    PriceSourceChainlink,
	}
}

// gmCL builds an Ondo GM asset with Chainlink-only feeds (no Pyth).
func gmCL(label string, address common.Address, clFeeds ChainlinkSessionFeeds) Asset {
	return Asset{
		Label:          label,
		Address:        address,
		ChainlinkFeeds: clFeeds,
		Multiplier:     Multiplier{Type: MultiplierOndoGM},
		PriceSource:    PriceSourceChainlink,
	}
}

// cl is a shorthand for building ChainlinkSessionFeeds.
func cl(reg, ext, on string) ChainlinkSessionFeeds {
	return ChainlinkSessionFeeds{Reg: reg, Ext: ext, On: on}
}

// noCL returns empty ChainlinkSessionFeeds (asset not available on Chainlink).
func noCL() ChainlinkSessionFeeds { return ChainlinkSessionFeeds{} }

// addr maps GM token symbols to their BSC ERC-20 addresses
// (PoppieEulerBSC data/token-addresses.json).
var addr = map[string]common.Address{
	"NVDAon":  common.HexToAddress("0xa9ee28c80f960b889dfbd1902055218cba016f75"),
	"TSLAon":  common.HexToAddress("0x2494b603319d4d9f9715c9f4496d9e0364b59d93"),
	"GOOGLon": common.HexToAddress("0x091fc7778e6932d4009b087b191d1ee3bac5729a"),
	"CRCLon":  common.HexToAddress("0x992879cd8ce0c312d98648875b5a8d6d042cbf34"),
	"QQQon":   common.HexToAddress("0x0cde6936d305d5b34667fc46425e852efd73559a"),
	"MSFTon":  common.HexToAddress("0x6bfe75d1ad432050ea973c3a3dcd88f02e2444c3"),
	"INTCon":  common.HexToAddress("0xa528caaa2f96090e379d43f90834c75df54d6e74"),
	"MUon":    common.HexToAddress("0x8b6acf6041a81567f012ff6a4c6d96d5818d74bf"),
	"AAPLon":  common.HexToAddress("0x390a684ef9cade28a7ad0dfa61ab1eb3842618c4"),
	"SPYon":   common.HexToAddress("0x6a708ead771238919d85930b5a0f10454e1c331a"),
	"AMZNon":  common.HexToAddress("0x4553cfe1c09f37f38b12dc509f676964e392f8fc"),
	"SNDKon":  common.HexToAddress("0x4fd67cb8cfedc718bac984b5936abe3330d0a2a4"),
	"METAon":  common.HexToAddress("0xd7df5863a3e742f0c767768cdfcb63f09e0422f6"),
	"AMDon":   common.HexToAddress("0x9f16e46c73b43bdb70861247d537bee4ea18f639"),
	"COINon":  common.HexToAddress("0xf8589b526fdd65f7f301c605a6e04f0f1b4b3620"),
	"NFLXon":  common.HexToAddress("0x7048f5227b032326cc8dbc53cf3fddd947a2c757"),

	"MSTRon":  common.HexToAddress("0x7313ea16493b2f55054df0131a3a14b043ec8992"),
	"TSMon":   common.HexToAddress("0xc37042a7a4fa510d8884a433762ab87257b91965"),
	"ORCLon":  common.HexToAddress("0x03e4bd1ea53f1da84513da0319d1f03dd1bbcf93"),

	"RKLBon":  common.HexToAddress("0xb4d695569236273745b4cd54b539b1b9cc1513af"),
	"BABAon":  common.HexToAddress("0xd5964f3fcee8d649995ab88f04b8982539c282d2"),

	// new assets (batch 2)
	"AMCon":   common.HexToAddress("0x1d7b5e06fdbe4fd33f5c64c081e32b5d539751d0"),
	"ASMLon":  common.HexToAddress("0xb034f6cb52b7f2fd5a7eeeffca6b9adcd6b9a6f6"),
	"BMNRon":  common.HexToAddress("0x52ad57a7ea642e99a892afc79e937b383f1b59e9"),
	"CRWVon":  common.HexToAddress("0x76e39171cb665a35981e744e2ceb7012f76caeac"),
	"EWYon":   common.HexToAddress("0x12b7adc48416a103f63e7e6210f62c81dfb91fd0"),
	"HOODon":  common.HexToAddress("0x19601179a60f55ff6636f5d1a8b6671053bd60a8"),
	"IAUon":   common.HexToAddress("0xcb2a0f46f67dc4c58a316f1c008edef5c2311795"),
	"IONQon":  common.HexToAddress("0x40d8e1fbaf69173c47fa493feb50a84eec6b57ee"),
	"NBISon":  common.HexToAddress("0xee268780473e7a0e47bac41547c6e01512555a16"),
	"OKLOon":  common.HexToAddress("0xaf6c03acf72355ce98d0741302b78870b376428c"),
	"PLTRon":  common.HexToAddress("0x9351abd19f42101dd36025e495b98e910b255d78"),
	"SLVon":   common.HexToAddress("0x8b872732b07be325a8803cdb480d9d20b6f8d11b"),
	"SPCXon":  common.HexToAddress("0xd0a58bc9d88d3ff48c0294cb7e45937d0e41a928"),
	"STRCon":  common.HexToAddress("0x71e9dc9debc18650bd2342b93623b88c2ad00c89"),
	"TLTon":   common.HexToAddress("0xf69e40069ac227c11459e3f4e8a446b3401616b6"),
	"USOon":   common.HexToAddress("0x94174e3d1335db402dd03a092f7aa7ac2cb32be4"),
}

// EthereumAssets is the asset list for Ethereum mainnet.
// TODO: populate before deploying.
var EthereumAssets = []Asset{}

// BSCAssets is the asset list for BNB Smart Chain. Every address has a live
// sValue on the BSC SyntheticSharesOracle. NFLX has a Chainlink reg-only
// feed (v8 schema) so it only pushes during regular market hours.
var BSCAssets = []Asset{
	gmExt("AAPLon", addr["AAPLon"],
		"0x49f6b65cb1de6b10eaf75e7c03ca029c306d0357e91b5311b175084a5ad55688",
		"0x8c320e4cd87c6cef41513aead15db413cf9253211923fef6e87187a7f6688906",
		"0x5a207c4aa0114baecf852fcd9db9beb8ec715f2db48caa525dbd878fd416fb09",
		"0x241b9a5ce1c3e4bfc68e377158328628f1b478afaa796c4b1760bd3713c2d2d2",
		cl("0x000bbd87a23775b4c11092ae9a1fc7b3393636ae1dbb9f1ef460f845c0f4cff1",
			"0x000b8b9394931d376dbfd988ab3e459b1954ca10880d6a2ec706cd2573910b5b",
			"0x000b313c8a4997a3bc871130415ffeb42cd37b79cf68c11478780650cc553c0b")),
	gmExt("AMDon", addr["AMDon"],
		"0x3622e381dbca2efd1859253763b1adc63f7f9abb8e76da1aa8e638a57ccde93e",
		"0x441bc31e56932a8764a3bdb90059ca540e41c669dc0641e38b57b5e0606301ed",
		"0x6969003ef4c5fbb3b57a6be3883102362d05572c2dc7f72b767ad48f4206204b",
		"0x7178689d88cdd76574b64438fc57f4e57efaf0bf5f9593ee19c10e46a3c5b5cf",
		cl("0x000b122bc7189267b8c0f0759c71895809633b1aaa0c71ffb31f81ddb5d56849",
			"0x000bdf6a4208614908179a6733c471285afa262922176c9134a70408a81485c9",
			"0x000b10cf45e17f33a55545eca3f47ded344d007b8c21fc02bf36c867434f70fe")),
	gmExt("AMZNon", addr["AMZNon"],
		"0xb5d0e0fa58a1f8b81498ae670ce93c872d14434b72c364885d4fa1b257cbb07a",
		"0x82c59e36a8e0247e15283748d6cd51f5fa1019d73fbf3ab6d927e17d9e357a7f",
		"0x62731dfcc8b8542e52753f208248c3e73fab2ec15422d6f65c2decda71ccea0d",
		"0x4ec1330b56eca05037c6b5a51d05f73db79bf3b4d29899881acd27966af184b4",
		cl("0x000bfb41659084e9ea0ea672b12b7878d88511dcac813d82435da65df946f65c",
			"0x000b2544d6c3acec0820a38daff371b844cc2415f57f9648a2238a0b3076e868",
			"0x000b9bbaa779d3bf05d3f2a91942a3bc0a5ad36f80b1499f77dc63a1a4056693")),
	gmExt("BABAon", addr["BABAon"],
		"0x72bc23b1d0afb1f8edef20b7fb60982298993161bc0fd749587d6f60cd1ee9a3",
		"0xffeec5e9688e8ab6c2d436981931a654c1d19ac6e69738d703fac6994acb1efa",
		"0x1cd49d795b87db75be45358a14b5b9ed176db4271a3101a79063c1987447eb77",
		"0x872683454ddad20696781b9af88c30dcf2c231ad122d4d0401b64c558b95bfd3",
		cl("0x000b08f60c5e9271179d802db6e41ee91e421e197ff181215cf2e06060b57b9b",
			"0x000be271831c97b701789bb89a2d2c2c581759b1f76771cecfa7875643c05a82",
			"0x000be785c79fe3c2b177191874c474481cda21221c0febb74062654079a46384")),
	gmExt("COINon", addr["COINon"],
		"0xfee33f2a978bf32dd6b662b65ba8083c6773b494f8401194ec1870c640860245",
		"0x8bdee6bc9dc5a61b971e31dcfae96fc0c7eae37b2604aa6002ad22980bd3517c",
		"0x5c3bd92f2eed33779040caea9f82fac705f5121d26251f8f5e17ec35b9559cd4",
		"0x42ded7a3ed036606ab22ece1c942f6f9245a67f6f4ec27cfad5974d45fe9d6b6",
		cl("0x000b62fc4d58f3dabed28da0d3cd97c6acd1914595130b31e6e6ee6606aa08c9",
			"0x000bf92a5a7fcfb038408e46e94face3cba9df002895d86c8a17966b5244655b",
			"0x000bf8d8b0a597c6bbbdf4144ed52debda30a0410730b2d0ae7444ec2fed6393")),
	gmExt("CRCLon", addr["CRCLon"],
		"0x92b8527aabe59ea2b12230f7b532769b133ffb118dfbd48ff676f14b273f1365",
		"0xb6ce1644a22bb348f89a81696141c1caaca5e7ea83de289a44fba1a9897ca2d6",
		"0x9bdba52fbb3d588d573928b1e781c6441e446a83c011fed92d8362c5b309ce02",
		"0x63cc3973d36735f8b1725f1069a7ddee200db1570573674da916282fde15dd0e",
		cl("0x000b0f23ed61bc8d9ed03d808b673d43fd347070283897878c2e0e680712c490",
			"0x000bb32d2241caa7f571bf6aa112f31ff9ba62892819d120c551a376cef47e2b",
			"0x000b409e5d173b2245fdf0062721ff45d88421a99e2b7838084aa7c6870f10cc")),
	gmExt("GOOGLon", addr["GOOGLon"],
		"0x5a48c03e9b9cb337801073ed9d166817473697efff0d138874e0f6a33d6d5aa6",
		"0x43c3a42db1a663a22551d6c35d5bab823e86c1a05f27de3dd900e68952fce175",
		"0x88d0800b1649d98e21b8bf9c3f42ab548034d62874ad5d80e1c1b730566d7f61",
		"0x07d24bb76843496a45bce0add8b51555f2ea02098cb04f4c6d61f7b5720836b4",
		cl("0x000b1a2aa24db17599e5003a09bcd5e2a15ef66f79c2dca4dde108ab923b1e97",
			"0x000ba0be5e4c3746e3ebccec37362d9640ae6e9fee07bbb95ebdfd37d0220355",
			"0x000b2630095c8e9f31bde1f89f6b99106f7740649b7a9bde504ad6f8cf52cfbc")),
	gmExt("INTCon", addr["INTCon"],
		"0xc1751e085ee292b8b3b9dd122a135614485a201c35dfc653553f0e28c1baf3ff",
		"0x1286070fae36dc773774de6e51d490bb70c84e3c541766125677ae5f8795dcb9",
		"0xc13d72c7cc29fc43ee51ff322803aaffd04611756e4e1a6ea03ed8d97d5602a3",
		"0x20e8ff9baf410664638c3ef80d091a13088cfcab442458e94642f39182cbff32",
		cl("0x000bf16af6af4150c32c2d67792807b1d200599124d6a1c11845450c08fb5b30",
			"0x000b83f70e4627d30cc7c64fc6021c9be2bb2b048db3347f62f08deec5b2f334",
			"0x000b9293e2bbffd6e078e26e316fd83b1fdee0a1576834823aaee19d90477ffb")),
	gmExt("METAon", addr["METAon"],
		"0x78a3e3b8e676a8f73c439f5d749737034b139bbbe899ba5775216fba596607fe",
		"0xce0999c4f22f35f00e8f9913694868d00279c0b9efbd7cb1c358bf2fd76295c9",
		"0x399f1e8f1c4a517859963b56f104727a7a3c7f0f8fee56d34fa1f72e5a4b78ef",
		"0x783a457c2fe5642c96a66ba9a2fe61f511e9a0b539e0ed2a443321978e4d65a1",
		cl("0x000bc63e601958daafb805b1eecc3972a0ad231e8c08c0432961b7b5c3251166",
			"0x000b2f98113576782a2bb2cecbbfd034d7c949d8457ff81dfa68b6b2927dc2ee",
			"0x000bd63dc623dc102eeed0fe61ae7a3e13a28961df9a79912147f0234706f7ef")),

	gmExt("MSFTon", addr["MSFTon"],
		"0xd0ca23c1cc005e004ccf1db5bf76aeb6a49218f43dac3d4b275e92de12ded4d1",
		"0xe8da97162840e7d6170094e0722900b1f2577dd1cc63cff10f91fc68a17eb2c9",
		"0x556b3e4dcc1c66448ba4054a0d9485545e3227ffc90a269f630620c5a38241ab",
		"0x8f98f8267ddddeeb61b4fd11f21dc0c2842c417622b4d685243fa73b5830131f",
		cl("0x000bc4bcae3f338a2496aeee763156b999465bda826a3ccc94987d32a98212ab",
			"0x000b473fc515c571af8f74d78f2db17af4dbfe1e4f7154ec734fa017d9969a9e",
			"0x000bcff8ee20831a5d4a5be560e193556ce0c7d3ec1d38277c0bb78d84332d6a")),
	gmExt("MSTRon", addr["MSTRon"],
		"0xe1e80251e5f5184f2195008382538e847fafc36f751896889dd3d1b1f6111f09",
		"0x1a11eb21c271f3127e4c9ec8a0e9b1042dc088ccba7a94a1a7d1aa37599a00f6",
		"0xd8b856d7e17c467877d2d947f27b832db0d65b362ddb6f728797d46b0a8b54c0",
		"0xc3055f49e1dc863a7f24d9b83e86fe10d7d16fb583bc6445505b01d230e0d647",
		cl("0x000b60dbfd8be8ac0870eeba3fb32dd1d7cc0ec0df1fe1b90a765ec28eb5bbbe",
			"0x000b46dbef269790c4c7a796c3dd4161c483005dd89689c1cd74cefb20bd3859",
			"0x000bb69c5a70ca5e224bdb96b82f58bfae38d8753b5a20978a5643da5ac56496")),
	gmExt("MUon", addr["MUon"],
		"0x152244dc24665ca7dd3f257b8f442dc449b6346f48235b7b229268cb770dda2d",
		"0x30df348330727819a3c3c1378d607825caff76093a73df125cb3b1ffe51da4b1",
		"0xde4b6c4e5966c44df0b8c1e7126bdea35723082a8cb873d9d6df19ef0f2fa7e4",
		"0x397d361aca271fc93eb9005843d2ec8877e1fa9a12f0809fdf3367b12c3b693a",
		cl("0x000bf544892aeae8b32bab3c57dc3b951dbdddd5f068de39b90bb71d8550981a",
			"0x000baeff5a154da366519da82c637800a5a0667082c49c0cbd90194711e5db51",
			"0x000b7eb92e80e2a89bc0629fd819c818619ce9705904f3b6d9babdd8fe8265f5")),
	gmExt("NFLXon", addr["NFLXon"],
		"0x8376cfd7ca8bcdf372ced05307b24dced1f15b1afafdeff715664598f15a3dd2",
		"0x81a3f7f89a88e9a0279b705f5a6670ad6d3702b9a7d3741423233a85d6758bab",
		"0xf3ae7810a11854aed92499250f89edd22409075dce2c17305fc33653522424c6",
		"0xa68f6030142bf1370f0963cd2d33b8aef33e4777a0331a63b383b88b2fd92dd7",
		cl("0x0008e9aa2aebbb1aa92cfa0494db3e0451859a97ed94edabdcb7a09d384c8a06", "", "")),
	gmExt("NVDAon", addr["NVDAon"],
		"0xb1073854ed24cbc755dc527418f52b7d271f6cc967bbf8d8129112b18860a593",
		"0x61c4ca5b9731a79e285a01e24432d57d89f0ecdd4cd7828196ca8992d5eafef6",
		"0x25719379353a508b1531945f3c466759d6efd866f52fbaeb3631decb70ba381f",
		"0xc949a96fd1626e82abc5e1496e6e8d44683ac8ac288015ee90bf37257e3e6bf6",
		cl("0x000b6aa036224454037bab103184565f6aa9ea589c3b349f6d8471ee753524b9",
			"0x000bb043961643d051393c085a4dd0cded6f67b4b71e47e9dcec739b7b3e2145",
			"0x000b47988e89f3e63e1d679c84b774e6c38bb9929ad9de6e5e56d657a80388a9")),
	gmExt("ORCLon", addr["ORCLon"],
		"0xe47ff732eaeb6b4163902bdee61572659ddf326511917b1423bae93fcdf3153c",
		"0x29edcaa4b31d363dde95e08b5b4af54795e2a81e13d48c1ce7631fd37a1b2260",
		"0xd6edb31efcc8864c92dbbc0c781b60deb59f6b72d2df8b84660aae3fa17f070c",
		"0xea4801b45b1d1559414d626beb36325883c4ec3563a16c72b3651951a38365a9",
		cl("0x000bc155a482d51136a7b004d971698c6593d3e02002981e6d67d42e8cbb8837",
			"0x000b82e0b8ead28661ed37a6ab1c3befd5a7f4bef6e05293cd100f569576382c",
			"0x000be0a29b3b9651736e5b80cac41be569ef9a0614aea7ba527d5c529574a334")),

	gmExt("QQQon", addr["QQQon"],
		"0x9695e2b96ea7b3859da9ed25b7a46a920a776e2fdae19a7bcfdf2b219230452d",
		"0xfbbbc98c9d0591ad0ca0b0e53ff2efb955fef8958ffa6890f5a3599e91ec1d49",
		"0xe0746896538f836f754adae0aff16859b33344736cbd85f2e36fb8ca057b9d26",
		"0x0eda5e8f3e5881e7e64971b02359250f9d70977e63940c4c9c0d77f54195f13e",
		cl("0x000bc47f698575ca7c80e92d0a9efe89a476266e000c0e13089ae92bc66c30b7",
			"0x000b6f141f7b651880dbad23ade440904ce00c31a5ca1c4944b6270e2af47dd7",
			"0x000b59dc1b9fb4305d750e501974eb6616c39d8c54f485bbb4f3d3ac3ce7dc91")),
	gmReg("RKLBon", addr["RKLBon"], "0x40589e289317e4fbd997b1a267606e20a1cc7c3e4689f9e5a5992957917816c8",
		cl("0x000bd872b1525fe758f57dc6e9bee0e33fc17fc06332df0a6ab2a3d3589d25d9",
			"0x000b433a2261eeac64d54c4cd8407d76aa144ac6f45be492fc30827f89725bcd",
			"0x000b3f2d503ccfddd61f74ce2242f16a122f37690a25bef4f5e3f6e1732c3b57")),
	gmExt("SNDKon", addr["SNDKon"],
		"0xc86a1f20cd7d5d07932baea30bcd8e479b775c4f51f82526bf1de6dc79fa3f76",
		"0x48e230c0358b0929990506693ed60343e1643de253aa8c4d9c53955cd55ef3cf",
		"0xb54284259e9635a62d18ae7b5a009ccf0aa4a5dd30296b2ac4c07cc195ccf9b8",
		"0xbd2c3ac72d7baa967190ed3333e28770cacc6b8a406e9e932a72ac508e3d252d",
		cl("0x000b66cf04bff50a9f98403e4fbb86ed1daf4683e5226721df19264b5b1fec55",
			"0x000b7d9a361f918aa09c8812f90997a9e31e0a6fac6efc0b619d066ff1c75e05",
			"0x000baa8244f4bbc0a173b23e3a84feb74540423c4da6b8266c35e21479dab43d")),
	gmExt("SPYon", addr["SPYon"],
		"0x19e09bb805456ada3979a7d1cbb4b6d63babc3a0f8e8a9509f68afa5c4c11cd5",
		"0x34f6ef70940cb9b6a37e030689612bf454f59f4a2fc5d3e03bdf2b330a088107",
		"0x5374a7d76a45ae2443cef351d10482b7bcc6ef5a928e75030d63b5fb3abe7cb5",
		"0x05d590e94e9f51abe18ed0421bc302995673156750e914ac1600583fe2e03f99",
		cl("0x000bc7e431fcd497f06b9e1dea869bcda3d05049d0601f3d1e56e64c8cdd05ac",
			"0x000b1a79f503e9b236bc13b01524d1955b5a4d5ff2e22d5a08404c35d23d7301",
			"0x000b0580ced23f9ae7fd77f817ad7e6aec23a04314454365cfe93060a9041bd3")),

	gmExt("TSLAon", addr["TSLAon"],
		"0x16dad506d7db8da01c87581c87ca897a012a153557d4d578c3b9c9e1bc0632f1",
		"0x42676a595d0099c381687124805c8bb22c75424dffcaa55e3dc6549854ebe20a",
		"0x2a797e196973b72447e0ab8e841d9f5706c37dc581fe66a0bd21bcd256cdb9b9",
		"0x713631e41c06db404e6a5d029f3eebfd5b885c59dce4a19f337c024e26584e26",
		cl("0x000b2dbed1640ead18d37338b75e4755630a900649261baf4ed79d9a749be13d",
			"0x000b9e87f3f1ac8e590e47cce07a3e964d94f2abd5692b2f92f1dbab79874b07",
			"0x000b67554457bf6c7e70d4d599d9634888fc8d79145c534ddd77ba1dae840107")),
	gmExt("TSMon", addr["TSMon"],
		"0xe722560a66e4ab00522ef20a38fa2ba5d1b41f1c5404723ed895d202a7af7cc4",
		"0x6ad383437975189ea6ff0efad3de790d34ff36091a5a24c965e5f047a5de45de",
		"0x763b87165de66edfce13a7c98c13eb781a44b01ff474b61a6155833b12a65ec3",
		"0x80273b24ebfcc7ec2de760e53aba72488ad7183d126763c6fd2eaec7d9309247",
		cl("0x000b71d05f6a427b37789d24446cd265124ba8de1663d41a2807b3b284550a5b",
			"0x000b4a7ec298658541da7a1aeaeab6c38e6fc544aabe2094f94c51a21a159c8e",
			"0x000bd914268412318c1ab2585e957acea5d7faab84e14d3306ef04b6826ca056")),

	// --- batch 2: Chainlink-only assets (no Pyth feeds) ---
	gmCL("AMCon", addr["AMCon"],
		cl("0x000bcb04385f07fca93ba82d1a1038a0fa3bee06ff0c78a27149d346fbad97b7",
			"0x000b70cc5542a211118a0e0904b4afc1bced460659e0340f71511c5f8a85c431",
			"0x000bcea11a6d12fd410aab490a735522b5d791b5e7c02e0fb58f9c82d00f5762")),
	gmCL("ASMLon", addr["ASMLon"],
		cl("0x000b07a053147e4103ae84f0d69b31e0a3e9712f551518c2442f534898c963e4",
			"0x000b00263540a3593942fd206922d277849481051a57475d20457c26ac43be16",
			"0x000b3434d91f2badc3be5fc082dae5b9ff4542502737bafeda305648ffae0748")),
	gmCL("BMNRon", addr["BMNRon"],
		cl("0x000b1e682d4d0ee0f7b7bdf7ec0fa281633dc5354a9dfdd19f4181afc71a5c66",
			"0x000b33334573822a45ae475e5b4ce184e47b7c7bdd0f7a590888634877afaeee",
			"0x000b3c3bbb44524b3638a218f506da340b2d1bebee8d0771d8f2ee9eafd915a6")),
	gmCL("CRWVon", addr["CRWVon"],
		cl("0x000b90d47f67b0e2001b79f41f8d4c9292e279b8612f2b76597b354da8677912",
			"0x000b3510cd1d159b349fb53591194ac7a5f6395c14a4b6a9ca1c4ad3d42d4608",
			"0x000bc1b8f36d53a9cfc8db12d69dccfa25bfd98fdf3541099d234c29e99a57d8")),
	gmCL("EWYon", addr["EWYon"],
		cl("0x000bcb9e393132da9c8c380535790d7129d7f889d14dcc95273c3b3817691f29",
			"0x000b361ae3bcf59a9995ed594976902dd42c74d4f03ed0242570382e808054d5",
			"0x000bd895f3a08b04d97f7e87aa0943691d61da40d9d7a14cf12d30618aeb2ac7")),
	gmCL("HOODon", addr["HOODon"],
		cl("0x000b80788b245522207ccfda6dc1189bb5a83dc8718d3c25691e081d9e0c05e1",
			"0x000b6f837319d5f6ea12e362bd67ab05f3ec95c46f09abae0869c8688f08837c",
			"0x000babb65d0ad2702c7e2b75e3a0ecfb09ec3b938a36044aaf6aa1b78a5d5402")),
	gmCL("IAUon", addr["IAUon"],
		cl("0x000bd5e6003f74b7829f83401550a32d4f150842b99f07ad2e4d2bbf6647b045",
			"0x000b3d849e6d2b657eabaed89d6c594e0ef3724e5e817beb0d211f2475c4a97f",
			"0x000b2100bacdf074b6536b21f14c2173e9b8f8b4a1eee8ec0653b23fc67b18eb")),
	gmCL("IONQon", addr["IONQon"],
		cl("0x000b7764c3b29bcf2e295805b582d4f644643b7204a88c0bce3178e8e34518d6",
			"0x000b2ebd067ded9d5c9c9b699f4f01a2860400f66c9ac365b7cfd8c9e9ea1db9",
			"0x000bda84eedf8bbd019fe555e98a926633163680998cfd2c88e1a430fa7f5245")),
	gmCL("NBISon", addr["NBISon"],
		cl("0x000bbb1764d3fe336d904e4a504e953371100abdc2455ad77e53328b032c5ee7",
			"0x000b4f398b7a8fbaf9106a506a912d756c1fd338f08caa651a7fcbf7082b552d",
			"0x000bc0c049c1c3bde9b02756d02e2998587c68d54a0258fc471c871d70c6cfcb")),
	gmCL("OKLOon", addr["OKLOon"],
		cl("0x000b4227da33e1677d2cf100866d34540081aa51071612e2ed3d74d3f1a4a272",
			"0x000b760f479dcbdb07e79596ae1ccad619569561424634854533c13b5d290dfc",
			"0x000b278e62af558809356cad72916815687c6a1ccb245d3a3c8e8506d025e53d")),
	gmCL("PLTRon", addr["PLTRon"],
		cl("0x000b0a2a7bd663521a7e191c71c9e120825c0419445ac614fb9dcd3eafeb6298",
			"0x000b074755a84b1919f59f6130fa7286c2358f16c8f2e5ff4ce9f3d772add438",
			"0x000b6f2c5fc8dc743481fc713ed92f48a4a3f2faf5d9590b8bce06183f5dcaf8")),
	gmCL("SLVon", addr["SLVon"],
		cl("0x000b487a184c12981bab8c6760a02888c9a5e62df3be3966bde3aec239cac703",
			"0x000bf7889bf35aba382afca0423d1872cf910541018a9d510307c08bc8262d8e",
			"0x000b64002e73720012c8612c29f0c9292e91e33604415f522060e77c19a3b6c3")),
	gmCL("SPCXon", addr["SPCXon"],
		cl("0x000b4f3c6cbfd4f0ba9c635b5dd3b188338c98a3f6b595615ddfdb3a75dee647",
			"0x000bcf66e80f961c095712a769887183616a62ece4b44e45ed0c66d7d6ae84a8",
			"0x000b53937a4182eec79ce521f013ba39e131e93793fc52d8a3cc945d46960b19")),
	// STRC: v11 reg/ext/on feeds not authorized; using v8 reg-only (like NFLX).
	// Upgrade to v11 when Chainlink grants access to the 3 v11 feeds.
	gmCL("STRCon", addr["STRCon"],
		cl("0x0008af7f045a765dfdc071b9e7bf16246d22bb3f80966a8a350d560354a88532", "", "")),
	gmCL("TLTon", addr["TLTon"],
		cl("0x000b4ac1ec1501fd93d9d0e9c4608bf92cbd5e2d68db0447d738e6220c408946",
			"0x000b8b8aabed69304c706cce511436448a00e1074c6db3a78276b47ab144319e",
			"0x000bfe67269c54fc23e6fa779ac8d53d24aba5be5bc66ec928d4909c3e365421")),
	gmCL("USOon", addr["USOon"],
		cl("0x000b9230d25912674be3bac3913a6d48b5933048b89cf5070acdea68dfb96534",
			"0x000b41282f5ed8676c5d670a9b4cd258bc7a3018fc70b7043854af592e3ea9aa",
			"0x000be95389790f65bcb20abda478ee3a24e14230f26ac983b6f6f2c39b7b1f24")),
}
