package conn

import "os"

// C2 placement control of the DSTREAM cost pair for #1583 (throwaway branch ab/cost-dsc2-*, never merged): unrelated no-op code of about the size of
// #1583's change in this package of the server binary (#1583 grows internal/conn's code by about 4.2 KB). It lives in a new non-test file of this package
// that sorts before every other file, so every function of the package linked after it moves, and it executes nothing: the c2NoopUnused functions are
// never called (the guard in c2NoopGuard is never true; it is referenced from a variable initialiser so the linker keeps them). Production behaviour and
// every instruction of every other function are unchanged.
var c2NoopPad [256]byte

func c2NoopUnused0(n int) int {
	s := 1
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+0)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+7)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+14)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+21)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+28)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+35)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+42)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+49)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+56)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+63)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+70)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+77)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+84)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+91)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+98)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+105)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+112)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+119)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused1(n int) int {
	s := 2
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+1)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+8)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+15)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+22)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+29)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+36)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+43)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+50)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+57)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+64)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+71)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+78)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+85)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+92)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+99)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+106)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+113)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+120)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused2(n int) int {
	s := 3
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+2)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+9)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+16)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+23)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+30)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+37)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+44)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+51)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+58)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+65)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+72)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+79)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+86)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+93)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+100)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+107)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+114)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+121)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused3(n int) int {
	s := 4
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+3)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+10)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+17)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+24)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+31)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+38)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+45)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+52)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+59)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+66)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+73)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+80)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+87)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+94)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+101)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+108)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+115)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+122)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused4(n int) int {
	s := 5
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+4)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+11)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+18)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+25)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+32)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+39)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+46)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+53)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+60)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+67)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+74)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+81)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+88)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+95)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+102)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+109)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+116)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+123)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused5(n int) int {
	s := 6
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+5)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+12)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+19)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+26)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+33)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+40)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+47)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+54)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+61)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+68)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+75)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+82)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+89)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+96)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+103)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+110)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+117)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+124)&255]) ^ (s >> 5)
	}
	return s
}

func c2NoopUnused6(n int) int {
	s := 7
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+6)&255]) ^ (s >> 1)
		s = s*33 + int(c2NoopPad[(i+13)&255]) ^ (s >> 2)
		s = s*35 + int(c2NoopPad[(i+20)&255]) ^ (s >> 3)
		s = s*37 + int(c2NoopPad[(i+27)&255]) ^ (s >> 4)
		s = s*39 + int(c2NoopPad[(i+34)&255]) ^ (s >> 5)
		s = s*41 + int(c2NoopPad[(i+41)&255]) ^ (s >> 6)
		s = s*43 + int(c2NoopPad[(i+48)&255]) ^ (s >> 7)
		s = s*45 + int(c2NoopPad[(i+55)&255]) ^ (s >> 8)
		s = s*47 + int(c2NoopPad[(i+62)&255]) ^ (s >> 9)
		s = s*49 + int(c2NoopPad[(i+69)&255]) ^ (s >> 10)
		s = s*51 + int(c2NoopPad[(i+76)&255]) ^ (s >> 11)
		s = s*53 + int(c2NoopPad[(i+83)&255]) ^ (s >> 12)
		s = s*55 + int(c2NoopPad[(i+90)&255]) ^ (s >> 13)
		s = s*57 + int(c2NoopPad[(i+97)&255]) ^ (s >> 1)
		s = s*59 + int(c2NoopPad[(i+104)&255]) ^ (s >> 2)
		s = s*61 + int(c2NoopPad[(i+111)&255]) ^ (s >> 3)
		s = s*63 + int(c2NoopPad[(i+118)&255]) ^ (s >> 4)
		s = s*65 + int(c2NoopPad[(i+125)&255]) ^ (s >> 5)
	}
	return s
}

var c2NoopRun = c2NoopGuard()

func c2NoopGuard() int {
	if len(os.Args) > 1<<30 {
		return c2NoopUnused0(len(os.Args)) + c2NoopUnused1(len(os.Args)) + c2NoopUnused2(len(os.Args)) + c2NoopUnused3(len(os.Args)) + c2NoopUnused4(len(os.Args)) + c2NoopUnused5(len(os.Args)) + c2NoopUnused6(len(os.Args))
	}
	return 0
}
