package githubutil

// PostMergeFollowUp records evidence that can first be collected after merge.
type PostMergeFollowUp struct {
	Owner    string `json:"owner"`
	Evidence string `json:"evidence"`
}
