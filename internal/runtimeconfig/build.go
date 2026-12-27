package runtimeconfig

import "errors"

// AdapterContract names the behaviour of the embedding adapters that a stored
// validation vouches for. Raise the number when a change makes earlier
// validations meaningless, for example another image preparation, vector size or
// request format. An ordinary new version of Carlina keeps it.
const AdapterContract = "galleryd.adapters.v1"

// ErrAdapterBuildProvenance reports a missing or malformed adapter contract.
var ErrAdapterBuildProvenance = errors.New("the embedding adapter contract is missing or malformed")
