package chunk

import "github.com/odvcencio/gotreesitter"

// errorWork bounds what outlining a tree's error nodes costs: the squares
// of their child counts add up to no more than those of one error node of
// 4096 children.
const errorWork = 4096 * 4096

// maxDepth is how deep a tree can nest and still be outlined: half of what
// the library's query cursor counts depth to. Past 65,535 it holds every
// match in progress, and 120 KB of calls nested 40,000 deep takes the
// outline eleven seconds.
const maxDepth = 1 << 15

// wideErrors reports whether the error nodes under root hold too many
// children to outline. The library's query cursor does work in proportion
// to an error node's child count at each of its children, so the outline
// costs the square of that count: 16 KiB of open brackets, one error node,
// takes it a second, and each doubling four times as long.
func wideErrors(root *gotreesitter.Node) bool {
	if !root.HasError() {
		return false
	}
	work := 0
	stack := []*gotreesitter.Node{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.IsError() {
			if work += n.ChildCount() * n.ChildCount(); work > errorWork {
				return true
			}
		}
		for _, c := range n.Children() {
			if c.HasError() {
				stack = append(stack, c)
			}
		}
	}
	return false
}
