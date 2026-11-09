module neuroplast.io/engram/enlaunch

go 1.24

require neuroplast.io/engram v0.0.0-00010101000000-000000000000

// In this repository enlaunch builds against the root module beside it. A
// program that requires enlaunch gets the root at the version above: a pushed
// commit, raised with go mod edit -require when enlaunch needs a newer root.
replace neuroplast.io/engram => ../
