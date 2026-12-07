package wire

func dsrPHFrames() map[Type]any {
	return map[Type]any{TypeSessionPhase: SessionPhase{}, TypeSessionUpgradeDrain: SessionUpgradeDrain{}}
}
