package wallet

type Atomos interface{ String() string }
type WalletAtom interface {
	Atomos
	Debit()
}
type BankAtomID struct{}

func (*BankAtomID) Charge() {}

type service struct{}

func (service) String() string { return "" }
func (service) Debit()         { new(BankAtomID).Charge() }
