package main

import (
	"encoding/xml"
	"net/url"
	"path/filepath"
	"strings"
)

// Infer only the known public Javadoc host from the POM selected by a Maven
// packaging or Javadoc command. Other link targets require explicit review.
func setupMavenUsesOracleJavadoc(root string, command executableShellCommand) bool {
	if command.DirDynamic {
		return false
	}
	pom := "pom.xml"
	canBuildJavadoc := false
	args := command.Args[1:]
	for i := 0; i < len(args); i++ {
		if args[i].Dynamic {
			return false
		}
		option, value, inline := strings.Cut(args[i].Text, "=")
		switch option {
		case "-f", "--file":
			if !inline {
				i++
				if i == len(args) || args[i].Dynamic {
					return false
				}
				value = args[i].Text
			}
			pom = value
		case "-Dmaven.javadoc.skip":
			if !inline || value == "true" {
				return false
			}
		case "package", "integration-test", "verify", "install", "deploy", "site":
			canBuildJavadoc = true
		default:
			canBuildJavadoc = canBuildJavadoc || strings.HasPrefix(option, "javadoc:")
		}
	}
	if !canBuildJavadoc || !filepath.IsLocal(pom) {
		return false
	}
	path := filepath.Join(command.Dir, pom)
	data, ok := setupReadRepositoryFile(root, path)
	if !ok {
		data, ok = setupReadRepositoryFile(root, filepath.Join(path, "pom.xml"))
	}
	if !ok {
		return false
	}
	var project struct {
		XMLName xml.Name `xml:"project"`
		Plugins []struct {
			Group string   `xml:"groupId"`
			ID    string   `xml:"artifactId"`
			Links []string `xml:"configuration>links>link"`
		} `xml:"build>plugins>plugin"`
	}
	if xml.Unmarshal(data, &project) != nil {
		return false
	}
	for _, plugin := range project.Plugins {
		if plugin.ID != "maven-javadoc-plugin" || (plugin.Group != "" && plugin.Group != "org.apache.maven.plugins") {
			continue
		}
		for _, link := range plugin.Links {
			address, err := url.Parse(strings.TrimSpace(link))
			if err == nil && address.Scheme == "https" && address.User == nil && strings.EqualFold(address.Hostname(), "docs.oracle.com") && (address.Port() == "" || address.Port() == "443") {
				return true
			}
		}
	}
	return false
}
