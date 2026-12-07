package extended

import (
	"fmt"
	"strings"

	expect "github.com/google/goexpect"
	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	exutil "github.com/openshift/machine-config-operator/test/extended-priv/util"
	logger "github.com/openshift/machine-config-operator/test/extended-priv/util/logext"
)

// ign32Unit describes a systemd unit in Ignition 3.x format.
type ign32Unit struct {
	Name     string  `json:"name"`
	Enabled  *bool   `json:"enabled,omitempty"`
	Contents *string `json:"contents,omitempty"`
}

var _ = g.Describe("[sig-mco][Suite:openshift/machine-config-operator/longduration][Serial][Disruptive] MCO GRUB password", func() {
	defer g.GinkgoRecover()

	var (
		oc  = exutil.NewCLI("mco-grub-password", exutil.KubeConfigPath())
		mcp *MachineConfigPool
	)

	g.JustBeforeEach(func() {
		mcp = GetCompactCompatiblePool(oc.AsAdmin())
		PreChecks(oc)
	})

	// https://issues.redhat.com/browse/SUPPORTEX-32172
	// https://access.redhat.com/solutions/7034104
	g.It("[OTP] Set a GRUB bootloader password on RHCOS nodes via MachineConfig [Disruptive]", func() {
		var (
			testID      = GetCurrentTestPolarionIDNumber()
			mcName      = fmt.Sprintf("mco-tc-%s-grub-password", testID)
			stampDate   = fmt.Sprintf("test%s", testID)
			stampFile   = fmt.Sprintf("/var/lib/.grub_password_%s", stampDate)
			userCfgPath = "/boot/grub2/user.cfg"
			scriptPath  = "/usr/local/bin/rhcos_set_grub_password.sh"
			serviceName = "rhcos-set-grub-password.service"
			testPassword = exutil.GetRandomString()
		)

		nodes := mcp.GetCoreOsNodesOrFail()
		if len(nodes) == 0 {
			g.Skip(fmt.Sprintf("No CoreOS nodes found in pool %s", mcp.GetName()))
		}

		exutil.By("Skip if cluster is not running RHEL 9 based RHCOS")
		// The KCS procedure (access.redhat.com/solutions/7034104) applies only to RHCOS based on
		// RHEL 9 (OCP 4.x). On RHCOS 10 (OCP 5.x+), grub.cfg no longer sources user.cfg and the
		// procedure cannot be safely applied. The GA feature (OCPSTRAT-113) will cover 5.x.
		skipTestIfRHELVersion(nodes[0], ">=", "10.0")
		logger.Infof("OK!\n")

		exutil.By("Verify GRUB pre-conditions on all nodes")
		for _, node := range nodes {
			// /boot/grub2/grub.cfg has restrictive permissions on RHCOS 5.x that prevent access
			// via chroot. Use nsenter to enter the host's mount namespace instead.
			grubCheck, err := node.DebugNodeWithOptions(nil, "nsenter", "-t", "1", "-m", "--", "bash", "-c",
				`if [[ $(grep -c 'source $prefix/user.cfg' '/boot/grub2/grub.cfg') != 1 ]]; then echo "NOT OK"; else echo "OK"; fi`)
			o.Expect(err).NotTo(o.HaveOccurred(), "Error checking grub.cfg pre-condition on node %s", node.GetName())
			if strings.Contains(grubCheck, "NOT OK") {
				g.Skip(fmt.Sprintf("Node %s does not meet GRUB pre-condition: grub.cfg does not source user.cfg. "+
					"Cluster may have been installed before OCP 4.11 or GRUB configuration has changed.", node.GetName()))
			}

			ostreeCheck, err := node.DebugNodeWithChroot("bash", "-c",
				`if [[ $(grep -c 'bls-append-except-default=grub_users=""' '/sysroot/ostree/repo/config') != 1 ]]; then echo "NOT OK"; else echo "OK"; fi`)
			o.Expect(err).NotTo(o.HaveOccurred(), "Error checking ostree pre-condition on node %s", node.GetName())
			if strings.Contains(ostreeCheck, "NOT OK") {
				g.Skip(fmt.Sprintf("Node %s does not meet GRUB pre-condition: ostree config is missing bls-append-except-default.", node.GetName()))
			}
		}
		logger.Infof("OK!\n")

		exutil.By("Generate GRUB password hash on a cluster node")
		node := nodes[0]
		hash, err := generateGRUBPasswordHash(node, testPassword)
		o.Expect(err).NotTo(o.HaveOccurred(), "Error generating GRUB password hash on node %s", node.GetName())
		o.Expect(hash).To(o.HavePrefix("grub.pbkdf2.sha512."), "Generated hash does not have expected GRUB PBKDF2 format")
		logger.Infof("OK!\n")

		exutil.By("Create MachineConfig with GRUB password script and systemd unit")
		script := buildGRUBPasswordScript(hash, stampFile, scriptPath)
		service := buildGRUBPasswordService(stampFile, scriptPath)

		scriptFile := ign32File{
			Path:     scriptPath,
			Mode:     PtrTo(0700),
			Contents: ign32Contents{Source: GetBase64EncodedFileSourceContent(script)},
		}
		enabled := true
		unit := ign32Unit{
			Name:     serviceName,
			Enabled:  &enabled,
			Contents: &service,
		}

		mc := NewMachineConfig(oc.AsAdmin(), mcName, mcp.GetName())
		mc.parameters = []string{
			fmt.Sprintf("FILES=[%s]", string(MarshalOrFail(scriptFile))),
			fmt.Sprintf("UNITS=[%s]", string(MarshalOrFail(unit))),
		}
		mc.skipWaitForMcp = true

		defer func() {
			exutil.By("Cleanup: delete MachineConfig and remove on-disk GRUB password files")
			mc.DeleteWithWait()
			// The MC deletion removes the script and service, but user.cfg and the stamp file persist
			// on disk since they were written at runtime (not managed by MCO). Clean them up manually.
			for _, n := range mcp.GetCoreOsNodesOrFail() {
				_, err := n.DebugNodeWithChroot("bash", "-c",
					fmt.Sprintf("rm -f %s", stampFile))
				if err != nil {
					logger.Warnf("Error removing stamp file %s from node %s: %v", stampFile, n.GetName(), err)
				}
				// Use nsenter to access /boot within the host's mount namespace.
				_, err = n.DebugNodeWithOptions(nil, "nsenter", "-t", "1", "-m", "--", "bash", "-c",
					fmt.Sprintf("mount -o remount,rw /boot && rm -f %s", userCfgPath))
				if err != nil {
					logger.Warnf("Error removing %s from node %s: %v", userCfgPath, n.GetName(), err)
				}
			}
			logger.Infof("OK!\n")
		}()

		mc.create()
		mcp.waitForComplete()
		logger.Infof("OK!\n")

		exutil.By("Verify GRUB password is correctly set on all nodes")
		for _, n := range mcp.GetCoreOsNodesOrFail() {
			logger.Infof("Verifying node %s", n.GetName())

			exutil.By(fmt.Sprintf("Check /boot/grub2/user.cfg on node %s", n.GetName()))
			// Use nsenter to read /boot files — they are inaccessible via chroot on RHCOS 5.x.
			userCfgContent, err := n.DebugNodeWithOptions(nil, "nsenter", "-t", "1", "-m", "--", "cat", userCfgPath)
			o.Expect(err).NotTo(o.HaveOccurred(),
				"/boot/grub2/user.cfg should be readable on node %s", n.GetName())
			o.Expect(userCfgContent).To(o.And(
				o.ContainSubstring(`set superusers="root"`),
				o.ContainSubstring("password_pbkdf2 root "+hash),
			), "Unexpected content in /boot/grub2/user.cfg on node %s", n.GetName())

			permissions, err := n.DebugNodeWithOptions(nil, "nsenter", "-t", "1", "-m", "--", "stat", "-c", "%a", userCfgPath)
			o.Expect(err).NotTo(o.HaveOccurred(), "Error checking permissions of %s on node %s", userCfgPath, n.GetName())
			o.Expect(strings.TrimSpace(permissions)).To(o.Equal("400"),
				"/boot/grub2/user.cfg should have mode 0400 on node %s", n.GetName())
			logger.Infof("OK!\n")

			exutil.By(fmt.Sprintf("Check rhcos-set-grub-password.service status on node %s", n.GetName()))
			svcStatus, err := n.DebugNodeWithChroot("systemctl", "status", serviceName, "--no-pager")
			// systemctl status exits non-zero for inactive (exited) units; don't check err
			_ = err
			o.Expect(svcStatus).To(o.Or(
				// Active (exited) with success on first run
				o.ContainSubstring("status=0/SUCCESS"),
				// Skipped on subsequent systemd evaluation due to stamp file (expected on rebooted nodes)
				o.ContainSubstring("start condition failed"),
			), "Unexpected service status on node %s:\n%s", n.GetName(), svcStatus)
			logger.Infof("OK!\n")

			exutil.By(fmt.Sprintf("Check stamp file exists on node %s", n.GetName()))
			rfStamp := NewRemoteFile(n, stampFile)
			o.Expect(rfStamp.Exists()).To(o.BeTrue(),
				"Stamp file %s should exist on node %s", stampFile, n.GetName())
			logger.Infof("OK!\n")
		}
	})
})

// generateGRUBPasswordHash generates a GRUB PBKDF2 password hash by running
// grub2-mkpasswd-pbkdf2 interactively on the given node via an expect session.
func generateGRUBPasswordHash(node *Node, password string) (string, error) {
	results, err := node.ExecuteDebugExpectBatch(2*DefaultExpectTimeout, getGRUBHashBatcher(password))
	if err != nil {
		return "", fmt.Errorf("expect session error: %w\nresults: %v", err, results)
	}
	// The last BExp matches the hash line; extract the full match from the last result.
	if len(results) == 0 {
		return "", fmt.Errorf("expect batch returned no results")
	}
	last := results[len(results)-1]
	if len(last.Match) == 0 {
		return "", fmt.Errorf("final expect match was empty; full results: %v", results)
	}
	hash := strings.TrimSpace(last.Match[0])
	if !strings.HasPrefix(hash, "grub.pbkdf2.") {
		return "", fmt.Errorf("unexpected hash format %q; full results: %v", hash, results)
	}
	return hash, nil
}

// getGRUBHashBatcher returns an expect batch that runs grub2-mkpasswd-pbkdf2
// interactively and captures the resulting hash.
func getGRUBHashBatcher(password string) []expect.Batcher {
	return []expect.Batcher{
		&expect.BExpT{R: "#", T: 60},
		&expect.BSnd{S: "chroot /host\n"},
		&expect.BExp{R: ".*"},
		&expect.BSnd{S: "grub2-mkpasswd-pbkdf2\n"},
		&expect.BExp{R: "Enter password:"},
		&expect.BSnd{S: password + "\n"},
		&expect.BExp{R: "Reenter password:"},
		&expect.BSnd{S: password + "\n"},
		&expect.BExp{R: `grub\.pbkdf2\.sha512\.\d+\S+`},
	}
}

// buildGRUBPasswordScript returns the content of the rhcos_set_grub_password.sh script.
func buildGRUBPasswordScript(hash, stampFile, scriptPath string) string {
	return fmt.Sprintf(`#!/bin/bash
set -euo pipefail

STAMPFILE="%s"
GRUBPASSWORD="%s"

main() {
  if [[ $(grep -c 'source $prefix/user.cfg' '/boot/grub2/grub.cfg') != 1 ]]; then
    echo "Invalid GRUB config: Missing user.cfg"
    return 1
  fi
  if [[ $(grep -c 'bls-append-except-default=grub_users=""' '/sysroot/ostree/repo/config') != 1 ]]; then
    echo "Invalid ostree repo config: Missing bls-append-except-default"
    return 1
  fi
  mount -o remount,rw /boot
  echo -e "set superusers=\"root\"\npassword_pbkdf2 root ${GRUBPASSWORD}" > /boot/grub2/user.cfg
  chmod 400 /boot/grub2/user.cfg
  touch "${STAMPFILE}"
}

main "${@}"
`, stampFile, hash)
}

// buildGRUBPasswordService returns the content of the rhcos-set-grub-password.service unit.
func buildGRUBPasswordService(stampFile, scriptPath string) string {
	return fmt.Sprintf(`[Unit]
Description=Set GRUB password
ConditionPathExists=!%s
RequiresMountsFor=/boot
Before=machine-config-daemon-firstboot.service kubelet.service

[Service]
Type=oneshot
RemainAfterExit=yes
MountFlags=slave
ExecStart=%s

[Install]
WantedBy=multi-user.target
`, stampFile, scriptPath)
}
