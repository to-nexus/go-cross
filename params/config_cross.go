package params

import (
	"math"
	"math/big"

	cmath "github.com/ethereum/go-ethereum/common/math"
)

var (
	// ##CROSS: config
	CrossChainConfig = &ChainConfig{
		ChainID:                 big.NewInt(612055),
		HomesteadBlock:          big.NewInt(0),
		DAOForkBlock:            big.NewInt(0),
		DAOForkSupport:          false,
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(math.MaxInt64), // ##CROSS: legacy sync
		ShanghaiTime:            newUint64(0),
		AdventureTime:           newUint64(0),          // ##CROSS: fork adventure
		CancunTime:              newUint64(1780282800), // 2026-06-01 03:00:00 UTC
		PragueTime:              newUint64(1780282800),
		BreakpointTime:          newUint64(1780282800), // ##CROSS: fork breakpoint
		BreakpointBravoTime:     newUint64(1797919200), // 2026-12-22 06:00:00 UTC // ##CROSS: fork breakpoint
		OsakaTime:               newUint64(1797919200),
		BlobScheduleConfig: &BlobScheduleConfig{
			Cancun: DefaultCancunBlobConfig,
			Prague: DefaultPragueBlobConfig,
			BPO1:   DefaultBPO1BlobConfig,
			BPO2:   DefaultBPO2BlobConfig,
		},
		Istanbul: &IstanbulConfig{
			EpochLength:              86400,
			BlockPeriodSeconds:       1,
			EmptyBlockPeriodSeconds:  0,
			RequestTimeoutSeconds:    5,
			ProposerPolicy:           0,
			Validators:               CrossGenesisValidators,
			MaxRequestTimeoutSeconds: newUint64(60),
			Beneficiary:              &BeneficiaryCross,
			ElasticityMultiplier:     newUint64(3),
			BaseFeeChangeDenominator: newUint64(8),
			// ##CROSS: basefee
			MaxBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e18)), // 1 Ether
			MinBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e9)),  // 1 Gwei
			// ##CROSS: istanbul posa
			PoSA: CrossPoSAConfig,
		},
		Transitions: []Transition{},
	}

	ZoneZeroChainConfig = &ChainConfig{
		ChainID:                 big.NewInt(612044),
		HomesteadBlock:          big.NewInt(0),
		DAOForkBlock:            big.NewInt(0),
		DAOForkSupport:          false,
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(math.MaxInt64), // ##CROSS: legacy sync
		ShanghaiTime:            newUint64(0),
		AdventureTime:           newUint64(0),          // ##CROSS: fork adventure
		CancunTime:              newUint64(1778814000), // 2026-05-15 03:00:00 UTC
		PragueTime:              newUint64(1778814000),
		BreakpointTime:          newUint64(1778814000), // ##CROSS: fork breakpoint
		BreakpointAlphaTime:     newUint64(1781240400), // 2026-06-12 05:00:00 UTC // ##CROSS: fork breakpoint
		BreakpointBravoTime:     newUint64(1794286800), // 2026-11-10 05:00:00 UTC // ##CROSS: fork breakpoint
		OsakaTime:               newUint64(1794286800),
		BlobScheduleConfig: &BlobScheduleConfig{
			Cancun: DefaultCancunBlobConfig,
			Prague: DefaultPragueBlobConfig,
			BPO1:   DefaultBPO1BlobConfig,
			BPO2:   DefaultBPO2BlobConfig,
		},
		Istanbul: &IstanbulConfig{
			EpochLength:              86400,
			BlockPeriodSeconds:       1,
			EmptyBlockPeriodSeconds:  0,
			RequestTimeoutSeconds:    5,
			ProposerPolicy:           0,
			Validators:               ZoneZeroGenesisValidators,
			MaxRequestTimeoutSeconds: newUint64(60),
			Beneficiary:              &BeneficiaryZoneZero,
			ElasticityMultiplier:     newUint64(3),
			BaseFeeChangeDenominator: newUint64(8),
			// ##CROSS: basefee
			MaxBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e18)), // 1 Ether
			MinBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e9)),  // 1 Gwei
			// ##CROSS: istanbul posa
			PoSA: ZoneZeroPoSAConfig,
		},
		Transitions: []Transition{},
	}

	CrossDev3ChainConfig = &ChainConfig{
		ChainID:                 big.NewInt(612088),
		HomesteadBlock:          big.NewInt(0),
		DAOForkBlock:            big.NewInt(0),
		DAOForkSupport:          false,
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(math.MaxInt64), // ##CROSS: legacy sync
		ShanghaiTime:            newUint64(0),
		AdventureTime:           newUint64(0), // ##CROSS: fork adventure
		CancunTime:              newUint64(1770076800),
		PragueTime:              newUint64(1770076800),
		BreakpointTime:          newUint64(1781164800), // ##CROSS: fork breakpoint
		BreakpointBravoTime:     newUint64(1793260800), // 2026-10-29 17:00:00 UTC // ##CROSS: fork breakpoint
		OsakaTime:               newUint64(1793260800), // 2026-10-29 17:00:00 UTC
		BlobScheduleConfig: &BlobScheduleConfig{
			Cancun: DefaultCancunBlobConfig,
			Prague: DefaultPragueBlobConfig,
			BPO1:   DefaultBPO1BlobConfig,
			BPO2:   DefaultBPO2BlobConfig,
		},
		Istanbul: &IstanbulConfig{
			EpochLength:              86400,
			BlockPeriodSeconds:       1,
			EmptyBlockPeriodSeconds:  0,
			RequestTimeoutSeconds:    5,
			ProposerPolicy:           0,
			Validators:               CrossDev3GenesisValidators,
			MaxRequestTimeoutSeconds: nil,
			Beneficiary:              &BeneficiaryCrossDev3,
			ElasticityMultiplier:     newUint64(3),
			BaseFeeChangeDenominator: newUint64(8),
			// ##CROSS: basefee
			MaxBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e18)), // 1 ether
			MinBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e9)),  // 1 Gwei
			// ##CROSS: istanbul posa
			PoSA: CrossDev3PoSAConfig,
		},
		Transitions: []Transition{
			{
				Block:    big.NewInt(9188602),
				GasLimit: newUint64(210000000),
			},
		},
	}

	CrossDevChainConfig = &ChainConfig{
		ChainID:                 big.NewInt(612066),
		HomesteadBlock:          big.NewInt(0),
		DAOForkBlock:            big.NewInt(0),
		DAOForkSupport:          false,
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(math.MaxInt64), // ##CROSS: legacy sync
		ShanghaiTime:            newUint64(0),
		AdventureTime:           newUint64(0), // ##CROSS: fork adventure
		CancunTime:              newUint64(1770076800),
		PragueTime:              newUint64(1770076800),
		BreakpointTime:          newUint64(1781164800), // ##CROSS: fork breakpoint
		BreakpointBravoTime:     newUint64(1793260800), // 2026-10-29 17:00:00 UTC // ##CROSS: fork breakpoint
		OsakaTime:               newUint64(1793260800), // 2026-10-29 17:00:00 UTC
		BlobScheduleConfig: &BlobScheduleConfig{
			Cancun: DefaultCancunBlobConfig,
			Prague: DefaultPragueBlobConfig,
			BPO1:   DefaultBPO1BlobConfig,
			BPO2:   DefaultBPO2BlobConfig,
		},
		Istanbul: &IstanbulConfig{
			EpochLength:              86400,
			BlockPeriodSeconds:       1,
			EmptyBlockPeriodSeconds:  0,
			RequestTimeoutSeconds:    5,
			ProposerPolicy:           0,
			Validators:               CrossDevGenesisValidators,
			MaxRequestTimeoutSeconds: newUint64(60),
			Beneficiary:              &BeneficiaryCrossDev,
			ElasticityMultiplier:     newUint64(3),
			BaseFeeChangeDenominator: newUint64(8),
			// ##CROSS: basefee
			MaxBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e18)), // 1 Ether
			MinBaseFee: (*cmath.HexOrDecimal256)(big.NewInt(1e9)),  // 1 Gwei
			// ##CROSS: istanbul posa
			PoSA: CrossDevPoSAConfig,
		},
		Transitions: []Transition{},
	}
	// ##

	// ##CROSS: fork
	CrossTestChainConfig = &ChainConfig{
		ChainID:                 big.NewInt(612055),
		HomesteadBlock:          big.NewInt(0),
		DAOForkBlock:            big.NewInt(0),
		DAOForkSupport:          false,
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(math.MaxInt64),
		ShanghaiTime:            newUint64(0),
		AdventureTime:           newUint64(0),
		CancunTime:              newUint64(0),
		PragueTime:              newUint64(0),
		BreakpointTime:          newUint64(0),
		BlobScheduleConfig: &BlobScheduleConfig{
			Cancun: DefaultCancunBlobConfig,
			Prague: DefaultPragueBlobConfig,
		},
		Istanbul: &IstanbulConfig{PoSA: &PoSAConfig{}},
	}
	// ##
)
