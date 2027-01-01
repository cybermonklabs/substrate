// Copyright 2027 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"fmt"
	"os"
	"syscall"

	"github.com/spf13/cobra"
)

func newStatCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stat PATH",
		Short: "Print the owner of PATH as UID:GID, without following a final symlink.",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			var st syscall.Stat_t
			if err := syscall.Lstat(args[0], &st); err != nil {
				return fmt.Errorf("lstat %s: %w", args[0], err)
			}
			_, err := fmt.Fprintf(os.Stdout, "%d:%d\n", st.Uid, st.Gid)
			return err
		},
	}
}
