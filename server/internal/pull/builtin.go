package pull

import _ "embed"

//go:embed builtin/github_releases.yaml
var BuiltinGitHubYAML string

//go:embed builtin/gitlab_releases.yaml
var BuiltinGitLabYAML string
