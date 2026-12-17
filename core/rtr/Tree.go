package rtr

import "github.com/rohanthewiz/rweb/consts"

// Tree represents a radix tree (compressed trie) for efficient route storage and lookup.
// The tree compresses common prefixes to minimize memory usage and traversal time.
//
// Structure example for routes /user, /users, /user/:id:
//
//	root
//	 └── "user"  (data: handler for /user)
//	      ├── "s" (data: handler for /users)
//	      └── ":" (parameter node)
//	           └── "id" (data: handler for /user/:id)
//
// Zero value is ready to use - the root node is embedded, not a pointer.
type Tree[T any] struct {
	root treeNode[T]
}

// Add adds a new element to the tree.
// The algorithm walks the tree and finds the optimal insertion point,
// splitting nodes when necessary to maintain the radix tree properties.
//
// Algorithm overview:
// 1. Walk down the tree matching prefixes
// 2. Split nodes when paths diverge
// 3. Create new nodes for remaining path segments
// 4. Handle special nodes (parameters and wildcards)
//
// The implementation modifies the tree in-place for efficiency.
func (tree *Tree[T]) Add(path string, data T) {
	checkRouteBytes(path)

	// Search tree for equal parts until we can no longer proceed
	i := 0      // Current position in the path string
	offset := 0 // Start of the current node's prefix in the path
	node := &tree.root

	for {
	begin:
		switch node.kind {
		case consts.RuneColon:
			// This only occurs when the same parameter based route is added twice.
			// Example:
			//   node: /post/:id|
			//   path: /post/:id|
			// Simply update the handler data.
			if i == len(path) {
				node.setData(data)
				return
			}

			// When we hit a separator after a parameter, we need to find
			// the next child node to continue traversal.
			// Example: /user/:id/posts where we're at the / after :id
			if path[i] == consts.RuneFwdSlash {
				node, offset, _ = node.end(path, data, i, offset)
				goto next
			}

		default:
			if i == len(path) {
				// Case 1: Exact match - path already exists
				// Example:
				//   node: /blog|
				//   path: /blog|
				if i-offset == len(node.prefix) {
					node.setData(data)
					return
				}

				// Case 2: Path is shorter than node prefix - need to split
				// Example:
				//   node: /blog|feed
				//   path: /blog|
				// Result: /blog| -> feed
				node.split(i-offset, "", data)
				return
			}

			// Case 3: Node prefix is fully matched, continue to children
			// Example:
			//   node: /|
			//   path: /|blog
			if i-offset == len(node.prefix) {
				var control flow
				node, offset, control = node.end(path, data, i, offset)

				switch control {
				case flowStop:
					return
				case flowBegin:
					goto begin
				case flowNext:
					goto next
				}
			}

			// Case 4: Paths diverge - need to split at the conflict point
			// Example:
			//   node: /b|ag
			//   path: /b|riefcase
			// Result: /b| -> ag, riefcase
			if path[i] != node.prefix[i-offset] {
				node.split(i-offset, path[i:], data)
				return
			}
		}

	next:
		i++
	}
}

// Lookup finds the data for the given path.
// This is a convenience wrapper around LookupAppend that collects parameters into a slice.
//
// The allocation for the parameter slice only occurs if the route actually has parameters.
func (tree *Tree[T]) Lookup(path string) (T, []Parameter) {
	return tree.LookupAppend(path, nil)
}

// lookupNoAllocParams is how many parameters LookupNoAlloc holds on its
// stack before it reports them. A route with more allocates once per lookup.
const lookupNoAllocParams = 8

// LookupNoAlloc finds the data for the given path and reports the matched
// route's parameters to addParameter, in route order.
//
// Parameters are reported only once the route is known: the walk may
// capture a :param and then find that the rest of the path does not match,
// and such a value must not reach the caller (see "Matching" below). So
// the walk
// collects them in a buffer on this function's stack first, and calls
// addParameter after. That costs no allocation for a route with up to
// lookupNoAllocParams parameters, but the buffer is zeroed on every call
// (256 bytes) and the walk is one frame further down: on the GitHub API
// routes a lookup costs ~4-10 ns more than the old walk, which called back
// as it went and so reported values of routes that did not match. A caller
// that keeps parameters in a slice of its own should use LookupAppend,
// which skips the buffer and the calls.
//
// On a miss, addParameter is not called and the zero value is returned.
func (tree *Tree[T]) LookupNoAlloc(path string, addParameter func(key string, value string)) T {
	var buf [lookupNoAllocParams]Parameter
	data, params := tree.LookupAppend(path, buf[:0])
	for _, p := range params {
		addParameter(p.Key, p.Value)
	}
	return data
}

// LookupAppend finds the data for the given path and appends the matched
// route's parameters to params, in route order, returning the extended
// slice. On a miss it returns the zero value and params as given: nothing
// is appended, though the array past len(params) may have been written.
//
// With room in params (a slice kept and reused by the caller, as rweb keeps
// one per pooled context) a lookup allocates nothing.
//
// The body is one call, so it inlines into RadixRouter.LookupAppend and the
// walk is the only frame a lookup adds. (The lookup used to skip the first
// loop iteration when path[0] equalled the root prefix's first byte. That
// test is the same work as the iteration itself, and leaving it out keeps
// this function small enough to inline.)
func (tree *Tree[T]) LookupAppend(path string, params []Parameter) (T, []Parameter) {
	data, params, _ := tree.root.walk(path, params)
	return data, params
}

// Matching: walk and search.
//
// Precedence. At each node, the next byte of the path is tried against a
// static child first, then the :param child, then the *wildcard child, and
// an alternative is tried only when everything before it found no route.
// That is a depth-first search, so the route that wins is the one whose
// pattern is static for longest, position by position, then a :param, then
// a *wildcard:
//
//	routes /static/*path, /:page          tree   "/" ─┬─ "static/" ── *path
//	                                                   └─ :page
//	GET /static/x   "static/" matches, *path takes "x"     → /static/*path
//	GET /stats      "stat" matches, then 's' ≠ 'i': nothing under "static/";
//	                back at "/", :page takes "stats"       → /:page
//
// Alternatives, and what each costs:
//
//   - A *wildcard costs nothing to keep: when the walk passes a node that has
//     one, the node and the rest of the path are saved, and the walk goes on.
//     Any failure further down falls back to the deepest wildcard saved, which
//     is the next one in the order above, since each wildcard passed is
//     ranked below everything under it.
//   - A :param alone (no static child for the byte) is taken directly.
//   - A :param beside a static child (a branch point) is the one alternative
//     that needs the walk to come back. Only search does that.
//
// So a lookup runs in two stages:
//
//	walk     one pass down the tree, no calls; the old algorithm, which is
//	   │     the whole depth-first search when no branch point is passed
//	   │     (each failure then has only wildcards to fall back to)
//	   └─ found nothing after passing a branch point
//	         │
//	search   the depth-first search proper, from the root: recursive at
//	         branch points, so it can try the :param once the static
//	         child's subtree has nothing
//
// A walk that passed a branch point and found a route needs no search: the
// static child is tried first anyway, so its route is the first in the
// order. Only a miss or a wildcard fallback after a branch point (a 404, or a
// :param shadowed by a static sibling, which used to be a 404) pays for a
// second pass. Why two stages rather than search alone: a call that may come
// back, inside the loop, makes the compiler save every value the loop
// carries to the stack before it, and it put those stores at the top of the
// loop body, on every node of every lookup, branch point or not. Measured on
// the GitHub API routes, search alone cost a static lookup 8.6 → 12 ns and a
// two-param one 28 → 37 ns.
//
// "Nothing matches" means a byte differs, the path runs out partway through
// a node, or the walk ends on a node where no route ends (hasData false: a
// junction such as "/ab" under /abc and /abd, or the "/users/" in front of
// /users/:id). All three fall back the same way.
//
// Parameters. A :param's value is appended when its segment is consumed,
// before the walk knows whether the rest of the path matches. A failure
// must not leave such values behind, or a wildcard handler (or a 404 page)
// would see the params of a route that did not match. So the length of
// params is noted when a wildcard is saved, and a fallback cuts params back
// to it before appending the wildcard's own value:
//
//	routes /users/:id/files/*path, /users/:id/files/:fid/meta
//	GET /users/7/files/a/b
//	  [id=7]                 wildcard saved after "/files/", keep = 1
//	  [id=7 fid=a]           "/meta" ≠ "/b": fall back
//	  [id=7 path=a/b]        params[:keep] + the wildcard's value
//
// A miss returns params cut back to the length it was given; so does a
// search that finds nothing under a branch point's static child.
//
// A :param never matches an empty segment: "/users//x" is not /users/:id
// with id "/x", and "/users/" is not /users/:id with id "". The second never
// reached the param (the path ends first); the first is refused where the
// walk would enter the param, so it falls back like any other failure.

// walk is the first stage of a lookup (see "Matching" above): one pass from
// the root, node, for path, appending the route's parameters to params. It
// returns the route's data, params and true, or the zero value, params cut
// back to the length it was given, and false. When it passes a branch point
// and finds nothing, it returns search's answer instead.
//
// The implementation uses several micro-optimizations:
//   - Unsigned integers for bounds checking
//   - Character range indexing instead of maps
//   - Goto statements to avoid function call overhead
//   - No call in the loop (search is a tail call), so nothing is saved to the
//     stack on the way round it
func (node *treeNode[T]) walk(path string, params []Parameter) (T, []Parameter, bool) {
	var (
		i              uint          // Current position in path (unsigned for faster bounds checks)
		root           = node        // Where search starts, if it has to
		fullPath       = path        // path is cut as the walk descends
		base           = len(params) // Length to cut back to on a miss
		wildcardPath   string        // Saved path suffix for wildcard fallback
		wildcard       *treeNode[T]  // Saved wildcard node for fallback
		wildcardParams int           // len(params) when wildcard was saved
		branched       bool          // A branch point was passed
	)

begin:
	// Search tree for equal parts until we can no longer proceed
	for i < uint(len(path)) {
		// The node prefix is fully matched, look for child nodes
		// Example:
		//   node: /|
		//   path: /|blog
		if i == uint(len(node.prefix)) {
			// Save wildcard node as fallback if no exact match is found later
			if node.wildcard != nil {
				wildcard = node.wildcard
				wildcardPath = path[i:]
				wildcardParams = len(params)
			}

			char := path[i]

			// Fast child lookup using character indexing
			// The indices array maps characters to child array positions
			if char >= node.startIndex && char < node.endIndex {
				index := node.indices[char-node.startIndex]

				if index != 0 {
					// A :param that could take this byte instead: a branch
					// point. (A '/' cannot start a :param's value.)
					if node.parameter != nil && char != consts.RuneFwdSlash {
						branched = true
					}
					node = node.children[index]
					path = path[i:]
					i = 1
					continue
				}
			}

			// Check for parameter node
			// Example:
			//   node: /|:id
			//   path: /|123
			// A '/' here would make an empty value: not a :param match.
			if node.parameter != nil && char != consts.RuneFwdSlash {
				node = node.parameter
				path = path[i:]
				i = 1

				// Extract parameter value until next slash or end of path
				for i < uint(len(path)) {
					// Parameter followed by more path segments
					// Example:
					//   node: /:id|/posts
					//   path: /123|/posts
					// A parameter node always has a "/" child (append gives
					// it one for the trailing slash, or the rest of the
					// route replaces it), so the index is never 0.
					if path[i] == consts.RuneFwdSlash {
						params = append(params, Parameter{node.prefix, path[:i]})
						index := node.indices[consts.RuneFwdSlash-node.startIndex]
						node = node.children[index]
						path = path[i:]
						i = 1
						goto begin
					}

					i++
				}

				// The path ends in the parameter; a route must end there too.
				if node.hasData {
					return node.data, append(params, Parameter{node.prefix, path}), true
				}
			}

			// No matching child found, try wildcard fallback
			// Example:
			//   node: /|*filepath
			//   path: /|static/image.png
			goto notFound
		}

		// Character mismatch - paths diverge
		// Example:
		//   node: /b|ag
		//   path: /b|riefcase
		if path[i] != node.prefix[i] {
			goto notFound
		}

		i++
	}

	// Exact match found, and a route ends at this node
	// Example:
	//   node: /blog|
	//   path: /blog|
	if i == uint(len(node.prefix)) && node.hasData {
		return node.data, params, true
	}

	// No exact match found: search, if a branch point was passed (it may
	// have a :param to try first); otherwise use the wildcard if available
	// Example:
	//   wildcard: /*filepath
	//   path: /static/css/main.css
	//   captures: filepath="static/css/main.css"
notFound:
	if branched {
		return root.search(fullPath, 0, params[:base])
	}

	if wildcard != nil {
		return wildcard.data, append(params[:wildcardParams], Parameter{wildcard.prefix, wildcardPath}), true
	}

	var empty T
	return empty, params[:base], false
}

// search is the second stage of a lookup (see "Matching" above): the
// depth-first search, from node, whose prefix is aligned with the start of
// path and whose first i bytes are known to equal path's. Its results are
// as for walk. It is walk's loop with one change: at a branch point, the
// static child's subtree is searched by a recursive call, and when nothing
// in it matches (its own wildcards included) the loop goes on into the
// :param, then to this call's fallback. A wildcard saved here ranks below
// both subtrees, so the recursive call starts with none.
//
// Keep the two loops in step: a change to how one matches is a change to
// both. TestLookupMatchesReference compares them with a reference matcher,
// on paths that do and do not pass branch points.
func (node *treeNode[T]) search(path string, i uint, params []Parameter) (T, []Parameter, bool) {
	var (
		base           = len(params) // Length to cut back to on a miss
		wildcardPath   string        // Saved path suffix for wildcard fallback
		wildcard       *treeNode[T]  // Saved wildcard node for fallback
		wildcardParams int           // len(params) when wildcard was saved
	)

begin:
	for i < uint(len(path)) {
		if i == uint(len(node.prefix)) {
			if node.wildcard != nil {
				wildcard = node.wildcard
				wildcardPath = path[i:]
				wildcardParams = len(params)
			}

			char := path[i]

			if char >= node.startIndex && char < node.endIndex {
				index := node.indices[char-node.startIndex]

				if index != 0 {
					child := node.children[index]

					// No :param to come back to: go on in this loop.
					if node.parameter == nil || char == consts.RuneFwdSlash {
						node = child
						path = path[i:]
						i = 1
						continue
					}

					// Branch point: the static subtree first. If it found
					// nothing, params is as it was, and the :param is next.
					if data, matched, ok := child.search(path[i:], 1, params); ok {
						return data, matched, true
					}
				}
			}

			if node.parameter != nil && char != consts.RuneFwdSlash {
				node = node.parameter
				path = path[i:]
				i = 1

				for i < uint(len(path)) {
					if path[i] == consts.RuneFwdSlash {
						params = append(params, Parameter{node.prefix, path[:i]})
						index := node.indices[consts.RuneFwdSlash-node.startIndex]
						node = node.children[index]
						path = path[i:]
						i = 1
						goto begin
					}

					i++
				}

				if node.hasData {
					return node.data, append(params, Parameter{node.prefix, path}), true
				}
			}

			goto notFound
		}

		if path[i] != node.prefix[i] {
			goto notFound
		}

		i++
	}

	if i == uint(len(node.prefix)) && node.hasData {
		return node.data, params, true
	}

notFound:
	if wildcard != nil {
		return wildcard.data, append(params[:wildcardParams], Parameter{wildcard.prefix, wildcardPath}), true
	}

	var empty T
	return empty, params[:base], false
}

// Map binds all handlers to a new one provided by the callback.
// This traverses the entire tree and applies the transformation to each node's data.
//
// Use cases:
// - Adding middleware wrapper to all routes
// - Converting handler types
// - Adding debugging or monitoring
//
// The transformation is applied in-place, modifying the existing tree.
func (tree *Tree[T]) Map(transform func(T) T) {
	tree.root.each(func(node *treeNode[T]) {
		node.data = transform(node.data)
	})
}
