// This program is compiled for TestGuestRootfs, which runs it in an image
// that it makes: it prints what the container sees of the image's files,
// and changes some of them.
package main

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
)

func main() {
	switch os.Args[1] {
	case "list":
		// Each file: its type and mode, owner, links, device, target and
		// extended attributes.
		for _, name := range os.Args[2:] {
			var st syscall.Stat_t
			if err := syscall.Lstat(name, &st); err != nil {
				fmt.Printf("%s: %v\n", name, err)
				continue
			}
			line := fmt.Sprintf("%s %o %d:%d links=%d", name, st.Mode, st.Uid, st.Gid, st.Nlink)
			if st.Mode&syscall.S_IFMT == syscall.S_IFCHR {
				line += fmt.Sprintf(" dev=%d:%d", st.Rdev>>8&0xfff, st.Rdev&0xff)
			}
			if target, err := os.Readlink(name); err == nil {
				line += " -> " + target
			}
			if st.Mode&syscall.S_IFMT == syscall.S_IFREG {
				data, err := os.ReadFile(name)
				check(err)
				line += fmt.Sprintf(" %q", truncate(data))
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFLNK {
				line += xattrs(name)
			}
			fmt.Println(line)
		}
		// Hard links are one file.
		var a, b syscall.Stat_t
		check(syscall.Stat("/hard1", &a))
		check(syscall.Stat("/hard2", &b))
		fmt.Println("hard links are one file:", a.Ino == b.Ino)
	case "change":
		// A change through one name of a hard link shows through the
		// other; a file of the image goes, and a new one comes.
		check(os.WriteFile("/hard2", []byte("changed through hard2"), 0644))
		data, err := os.ReadFile("/hard1")
		check(err)
		fmt.Printf("/hard1 %q\n", data)
		check(os.Remove("/suid"))
		check(os.WriteFile("/new", []byte(os.Args[2]), 0600))
		check(os.Chown("/owned/file", 0, 0))
		data, err = os.ReadFile("/new")
		check(err)
		fmt.Printf("/new %q\n", data)
	case "files":
		// Each file of a volume: its type and mode, owner, and content or
		// target.
		for _, name := range os.Args[2:] {
			var st syscall.Stat_t
			if err := syscall.Lstat(name, &st); err != nil {
				fmt.Printf("%s: %v\n", name, err)
				continue
			}
			line := fmt.Sprintf("%s %o %d:%d", name, st.Mode, st.Uid, st.Gid)
			if target, err := os.Readlink(name); err == nil {
				line += " -> " + target
			}
			if st.Mode&syscall.S_IFMT == syscall.S_IFREG {
				data, err := os.ReadFile(name)
				check(err)
				line += fmt.Sprintf(" %q", truncate(data))
			}
			fmt.Println(line)
		}
	case "id":
		groups, err := os.Getgroups()
		check(err)
		fmt.Println(os.Getuid(), os.Getgid(), groups)
	case "links":
		for _, dir := range os.Args[3:] {
			check(os.Chdir(dir))
			if os.Args[2] == "make" {
				check(os.Mkdir("lib", 0755))
				check(os.WriteFile("lib/a", []byte("ok"), 0644))
				check(os.Symlink("lib", "lib64"))
				check(os.Symlink("lib64/a", "l"))
				check(os.Symlink("/hard1", "absolute"))
				check(os.Symlink("missing", "dangling"))
			}
			local, err := os.ReadFile("l")
			check(err)
			absolute, err := os.ReadFile("absolute")
			check(err)
			dangling, err := os.Readlink("dangling")
			check(err)
			fmt.Printf("%s: %s, %s, %s\n", dir, local, absolute, dangling)
		}
	case "read-only":
		err := os.WriteFile("/new", nil, 0644)
		fmt.Println("write to a read-only root:", err)
	default:
		panic(os.Args[1])
	}
}

func xattrs(name string) string {
	buf := make([]byte, 4096)
	n, err := syscall.Listxattr(name, buf)
	if err != nil || n == 0 {
		return ""
	}
	names := strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00")
	slices.Sort(names)
	var out []string
	for _, x := range names {
		v := make([]byte, 256)
		k, err := syscall.Getxattr(name, x, v)
		check(err)
		out = append(out, fmt.Sprintf("%s=%x", x, v[:k]))
	}
	return " " + strings.Join(out, " ")
}

func truncate(data []byte) []byte {
	if len(data) > 32 {
		return append(bytes.Clone(data[:32]), "..."...)
	}
	return data
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
