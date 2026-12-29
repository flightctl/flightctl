package client

import (
	"fmt"
	"os"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/userutil"
)

func ExecuterForUser(username v1beta1.Username) (executer.Executer, error) {
	exec, _, err := executerForUser(username)
	return exec, err
}

func executerForUser(username v1beta1.Username) (executor executer.Executer, rootless bool, err error) {
	if username.IsCurrentProcessUser() {
		return executer.NewCommonExecuter(), os.Geteuid() != 0, nil
	}

	uid, gid, homeDir, err := userutil.LookupUser(username)
	if err != nil {
		return nil, false, fmt.Errorf("failed to lookup user %s: %w", username, err)
	}
	return executer.NewCommonExecuter(executer.WithHomeDir(homeDir), executer.WithUIDAndGID(uid, gid)), uid != 0, nil
}
