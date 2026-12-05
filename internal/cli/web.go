/*
Copyright (C) 2026 The GotCode Collective

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"gotcode.org/tally/internal/core"
	"gotcode.org/tally/internal/store"
	"gotcode.org/tally/internal/web"
)

func newWebCmd() *cobra.Command {
	var host string
	var port int
	var allowRemote bool
	var dataDir string

	cmd := &cobra.Command{
		Use:   "web",
		Short: "Start the local Tally web interface",
		Long: `Start a local HTTP web interface (Agile Board, Data Grid, Time Summary, Standup, and Task Editor)
backed by Tally's sharded Markdown store. Binds to 127.0.0.1 by default.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := web.ValidateBindHost(host, allowRemote); err != nil {
				return err
			}

			s, err := store.NewStore(dataDir)
			if err != nil {
				return err
			}
			app := core.NewApp(s)

			srv, err := web.NewServer(web.Config{
				App:         app,
				DataDir:     s.BaseDir,
				Host:        host,
				Port:        port,
				AllowRemote: allowRemote,
			})
			if err != nil {
				return err
			}

			addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("failed to listen on %s: %w", addr, err)
			}

			if allowRemote {
				fmt.Fprintln(os.Stderr, "Warning: --allow-remote is enabled; Tally web UI has no authentication.")
			}
			fmt.Printf("Tally web UI listening on http://%s\n", ln.Addr().String())
			fmt.Printf("  Data dir: %s\n", s.BaseDir)
			fmt.Println("  Press Ctrl+C to stop.")

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			return srv.Serve(ctx, ln)
		},
	}

	cmd.Flags().StringVar(&host, "host", web.DefaultHost, "Host/IP address to bind (loopback only unless --allow-remote is set)")
	cmd.Flags().IntVar(&port, "port", web.DefaultPort, "TCP port to listen on (0 for ephemeral port)")
	cmd.Flags().BoolVar(&allowRemote, "allow-remote", false, "Allow binding to non-loopback interfaces (unsafe on untrusted networks)")
	cmd.Flags().StringVar(&dataDir, "data-dir", "", "Override Tally task storage directory (defaults to ~/.local/share/tally/tasks)")

	return cmd
}
