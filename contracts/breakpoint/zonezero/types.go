// Copyright 2025 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

// Package zonezero contains the original ZoneZero Breakpoint runtimes from go-cross bbfcdb49559801ed8a5bcefa3a312359897489aa.
package zonezero

import _ "embed"

var (
	//go:embed validator_set
	ValidatorSetCode string
	//go:embed stake_hub
	StakeHubCode string
	//go:embed reward_hub
	RewardHubCode string
	//go:embed validator_slash
	ValidatorSlashCode string
)
