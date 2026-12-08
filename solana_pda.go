package portfolio

import (
	"crypto/sha256"
	"errors"
	"math/big"
)

// Curve25519's field prime and the twisted Edwards constant d = -121665/121666, for telling
// whether 32 bytes are a point on the curve.
var (
	solanaFieldPrime = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	solanaEdwardsD   = func() *big.Int {
		d := new(big.Int).ModInverse(big.NewInt(121666), solanaFieldPrime)
		d.Mul(d, big.NewInt(-121665))
		return d.Mod(d, solanaFieldPrime)
	}()
	solanaHalfPrime = new(big.Int).Rsh(new(big.Int).Sub(solanaFieldPrime, big.NewInt(1)), 1)
)

// solanaOnCurve reports whether key decompresses to an Ed25519 point, as the runtime decides it:
// y is read little-endian without its sign bit and reduced, and the point exists when
// x² = (y²-1)/(d·y²+1) has a square root. ponytail: math/big, a few microseconds a key; an
// edwards25519 package would be faster if PDAs are ever derived by the thousand.
func solanaOnCurve(key []byte) bool {
	le := make([]byte, 32)
	for i := range 32 {
		le[31-i] = key[i]
	}
	le[0] &= 0x7f
	y := new(big.Int).SetBytes(le)
	y.Mod(y, solanaFieldPrime)
	y2 := new(big.Int).Mul(y, y)
	u := new(big.Int).Sub(y2, big.NewInt(1))
	v := new(big.Int).Mul(solanaEdwardsD, y2)
	v.Add(v, big.NewInt(1))
	inverse := new(big.Int).ModInverse(v.Mod(v, solanaFieldPrime), solanaFieldPrime)
	x2 := u.Mul(u, inverse)
	x2.Mod(x2, solanaFieldPrime)
	if x2.Sign() == 0 {
		return true
	}
	return new(big.Int).Exp(x2, solanaHalfPrime, solanaFieldPrime).Cmp(big.NewInt(1)) == 0
}

// solanaFindProgramAddress is the program-derived address of seeds under program, with the
// highest bump that puts it off the curve, as find_program_address returns it.
func solanaFindProgramAddress(seeds [][]byte, program string) (string, error) {
	programKey, err := solanaDecodeKey(program)
	if err != nil {
		return "", err
	}
	for bump := 255; bump >= 0; bump-- {
		hash := sha256.New()
		for _, seed := range seeds {
			hash.Write(seed)
		}
		hash.Write([]byte{byte(bump)})
		hash.Write(programKey)
		hash.Write([]byte("ProgramDerivedAddress"))
		key := hash.Sum(nil)
		if !solanaOnCurve(key) {
			return solanaEncodeKey(key), nil
		}
	}
	return "", errors.New("no program address for these seeds")
}
