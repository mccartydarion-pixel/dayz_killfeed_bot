package linking

import (
	"errors"
	"testing"
	"time"
)

func check(steps ...string) *Challenge {
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	return &Challenge{Status: ChallengeOpen, Steps: steps, CreatedAt: at, ExpiresAt: at.Add(ChallengeFor)}
}

func TestChallengeAdvance(t *testing.T) {
	c := check("A", "B", "C", "D")
	at := c.CreatedAt
	step := func(e string) bool { at = at.Add(5 * time.Second); return c.Advance(e, at) }
	step("A")
	step("B")
	if c.StepIndex != 2 {
		t.Fatal(c.StepIndex)
	}
	step("D") // wrong: back to the start
	if c.StepIndex != 0 || c.Wrong != 1 {
		t.Fatalf("%+v", c)
	}
	for _, e := range []string{"A", "B", "C", "D"} {
		step(e)
	}
	if c.Status != ChallengePassed {
		t.Fatalf("%+v", c)
	}
	if step("A") {
		t.Fatal("a finished check moved")
	}

	c = check("A", "B", "C", "D")
	at = c.CreatedAt
	step("A")
	at = at.Add(StepWindow)
	step("B") // too long after A
	if c.StepIndex != 0 {
		t.Fatalf("a slow answer counted: %+v", c)
	}

	c = check("A", "B", "C", "D")
	at = c.CreatedAt
	for n := 0; n < 50 && c.Status == ChallengeOpen; n++ {
		step("Z")
	}
	if c.Status != ChallengeFailed || c.Wrong != 5 {
		t.Fatalf("%+v", c)
	}
}

func TestPickStepsAreDifferentAndRandom(t *testing.T) {
	seen := map[string]bool{}
	for n := 0; n < 200; n++ {
		s, err := pickSteps(ChallengeSteps)
		if err != nil || len(s) != ChallengeSteps {
			t.Fatal(s, err)
		}
		key, in := "", map[string]bool{}
		for _, x := range s {
			if in[x] {
				t.Fatalf("a gesture twice: %v", s)
			}
			in[x], key = true, key+x
			if _, ok := GestureFor(x); !ok {
				t.Fatal(x)
			}
		}
		seen[key] = true
	}
	if len(seen) < 190 {
		t.Fatalf("only %d of 200 checks differ", len(seen))
	}
}

func TestNormalizeName(t *testing.T) {
	for _, bad := range [][2]string{{PlatformPlayStation, "ab"}, {PlatformPlayStation, "has space"}, {PlatformPlayStation, "seventeen_letters"}, {PlatformPlayStation, "<@123>"}, {PlatformXbox, ""}, {"PC", "Fine_Name"}} {
		if _, err := NormalizeName(bad[0], bad[1]); !errors.Is(err, ErrInvalidUsername) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, good := range [][2]string{{PlatformPlayStation, " Raven-One_1 "}, {PlatformXbox, "Major Nelson"}, {PlatformXbox, "Raven#1234"}} {
		if n, err := NormalizeName(good[0], good[1]); err != nil || len(n) == 0 {
			t.Errorf("%q: %v %v", good, n, err)
		}
	}
}

func TestChallengeEnds(t *testing.T) {
	c := check("EmoteSalute")
	at := c.CreatedAt
	for _, x := range []struct {
		after                   time.Duration
		usable, waiting, lapsed bool
	}{
		{time.Minute, true, false, false},
		{ChallengeFor, false, true, false},
		{ChallengeFor + LogGrace - time.Second, false, true, false},
		{ChallengeFor + LogGrace, false, false, true},
	} {
		now := at.Add(x.after)
		if c.Usable(now) != x.usable || c.Waiting(now) != x.waiting || c.Lapsed(now) != x.lapsed {
			t.Fatalf("after %s: %v %v %v", x.after, c.Usable(now), c.Waiting(now), c.Lapsed(now))
		}
	}
	c.Status = ChallengePassed
	if later := at.Add(24 * time.Hour); c.Usable(later) || c.Waiting(later) || c.Lapsed(later) {
		t.Fatal("a passed check is still shown")
	}
	var none *Challenge
	if none.Usable(at) || none.Waiting(at) || none.Lapsed(at) {
		t.Fatal("no check")
	}
}
