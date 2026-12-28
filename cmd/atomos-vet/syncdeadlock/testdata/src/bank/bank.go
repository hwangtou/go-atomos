package bank

type Atomos interface{ String() string }
type BankAtom interface {
	Atomos
	Charge()
}
type WalletAtomID struct{}

func (*WalletAtomID) Debit() {}

type service struct{}

func (service) String() string { return "" }
func (service) Charge()        { new(WalletAtomID).Debit() }
