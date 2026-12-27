package xcerb

// KnownAnswer is one known answer as the external tests read it.
type KnownAnswer struct {
	Arguments [][]float64
	Want      []float64
}

// Bits renders the answer as a server's.
func (a KnownAnswer) Bits() string { return knownAnswer{a.Arguments, a.Want}.bits() }

// KnownAnswers exposes the kernel's self-check to the external tests.
func (k Kernel) KnownAnswers() []KnownAnswer {
	out := make([]KnownAnswer, 0, len(k.answers))
	for _, a := range k.answers {
		out = append(out, KnownAnswer{a.arguments, a.want})
	}
	return out
}

// VerifyRegistration and VerifyAnswers expose the judgement of each step.
func (k Kernel) VerifyRegistration(registration string) error {
	return k.verifyRegistration(registration)
}
func (k Kernel) VerifyAnswers(answers string) error { return k.verifyAnswers(answers) }
