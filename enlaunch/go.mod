module neuroplast.io/engram/enlaunch

go 1.24

require neuroplast.io/engram v0.0.0-20261109185527-410ed58d6417

// In this repository enlaunch builds against the root module beside it. A
// program that requires enlaunch gets the root at the version above: a pushed
// commit, raised with go mod edit -require when enlaunch needs a newer root.
replace neuroplast.io/engram => ../
