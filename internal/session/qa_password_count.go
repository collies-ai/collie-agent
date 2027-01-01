package session

import (
	"errors"
	"math/big"
	"regexp/syntax"
	"slices"
)

// maxCountWork is how many steps counting may take, well under a second. Rules that need more are refused.
const maxCountWork = 20_000_000

var errUncountable = errors.New("must_match is too complex to tell how many passwords it leaves: make it simpler, with one short expression for each rule")

// countMatching is how many of the texts that places give match every expression, exactly. It follows all of them at once,
// character by character, and keeps only how many are at each state of the expressions.
func countMatching(places []string, must []string) (*big.Int, error) {
	c := counter{ids: map[string]int{}}
	first := ruleState{at: make([][]uint32, len(must))}
	for i, m := range must {
		tree, err := syntax.Parse(m, syntax.Perl)
		if err != nil {
			return nil, err
		}
		prog, err := syntax.Compile(tree.Simplify())
		if err != nil {
			return nil, err
		}
		c.progs = append(c.progs, prog)
		first.at[i] = []uint32{}
	}
	first.before = -1
	now := map[int]*big.Int{c.id(first): big.NewInt(1)}
	for _, place := range places {
		next := map[int]*big.Int{}
		for id, texts := range now {
			ways := map[int]int64{}
			for i := range len(place) {
				to, err := c.step(id, place[i])
				if err != nil {
					return nil, err
				}
				ways[to]++
			}
			for to, n := range ways {
				if c.work += 10; c.work > maxCountWork {
					return nil, errUncountable
				}
				if next[to] == nil {
					next[to] = new(big.Int)
				}
				next[to].Add(next[to], new(big.Int).Mul(texts, big.NewInt(n)))
			}
		}
		now = next
	}
	all := new(big.Int)
	for id, texts := range now {
		if !slices.ContainsFunc(c.after(c.states[id], -1).at, func(at []uint32) bool { return at != nil }) {
			all.Add(all, texts)
		}
	}
	if c.work > maxCountWork {
		return nil, errUncountable
	}
	return all, nil
}

// ruleState is what the expressions know after some characters.
type ruleState struct {
	at     [][]uint32 // for each one, the instructions it waits at, in order; nil once it matched
	before rune       // the last character, as far as \b and ^ tell them apart: 'a', '-' or -1 at the start
}

type counter struct {
	progs  []*syntax.Prog
	ids    map[string]int
	states []ruleState
	steps  [][128]int // by state and character, the next state + 1
	work   int
}

func (c *counter) id(s ruleState) int {
	var key []byte
	open := false
	for _, at := range s.at {
		if at == nil {
			key = append(key, 'm')
			continue
		}
		open = true
		for _, pc := range at {
			key = append(key, 'i', byte(pc>>24), byte(pc>>16), byte(pc>>8), byte(pc))
		}
		key = append(key, '.')
	}
	if open { // else nothing that follows matters
		key = append(key, byte(s.before))
	}
	id, known := c.ids[string(key)]
	if !known {
		id = len(c.states)
		c.ids[string(key)] = id
		c.states, c.steps = append(c.states, s), append(c.steps, [128]int{})
	}
	return id
}

func (c *counter) step(id int, char byte) (int, error) {
	c.work++
	if c.steps[id][char] == 0 {
		to := c.id(c.after(c.states[id], rune(char)))
		c.steps[id][char] = to + 1
	}
	if c.work > maxCountWork {
		return 0, errUncountable
	}
	return c.steps[id][char] - 1, nil
}

// after is the state one character later, or at the end of the text with -1. An expression can start to match at any
// character, as in regexp.Match.
func (c *counter) after(s ruleState, char rune) ruleState {
	next := ruleState{at: make([][]uint32, len(s.at)), before: '-'}
	if syntax.IsWordChar(char) {
		next.before = 'a'
	}
	holds := syntax.EmptyOpContext(s.before, char)
	for i, prog := range c.progs {
		if s.at[i] == nil {
			continue
		}
		seen, matched, to := make([]bool, len(prog.Inst)), false, []uint32{}
		c.work += len(prog.Inst)/8 + 1
		todo := append(slices.Clone(s.at[i]), uint32(prog.Start))
		for len(todo) > 0 && !matched {
			pc := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if seen[pc] {
				continue
			}
			seen[pc] = true
			c.work++
			switch in := &prog.Inst[pc]; in.Op {
			case syntax.InstMatch:
				matched = true
			case syntax.InstAlt, syntax.InstAltMatch:
				todo = append(todo, in.Out, in.Arg)
			case syntax.InstCapture, syntax.InstNop:
				todo = append(todo, in.Out)
			case syntax.InstEmptyWidth:
				if syntax.EmptyOp(in.Arg)&^holds == 0 {
					todo = append(todo, in.Out)
				}
			case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
				if char >= 0 && in.MatchRune(char) {
					to = append(to, in.Out)
				}
			}
		}
		if !matched {
			slices.Sort(to)
			next.at[i] = slices.Compact(to)
		}
	}
	return next
}
