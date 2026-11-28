%global debug_package %{nil}

Name:           sentra
Version:        1.0.0
Release:        1%{?dist}
Summary:        Lightweight local web development suite for Fedora Workstation

License:        MIT
URL:            https://github.com/HardOnLife/sentra
Source0:        %{url}/archive/v%{version}/%{name}-%{version}.tar.gz

BuildRequires:  golang >= 1.22
BuildRequires:  gtk4-devel
BuildRequires:  libadwaita-devel

Requires:       gtk4
Requires:       libadwaita
Requires:       ca-certificates
Requires:       polkit
Recommends:     mariadb-server
Recommends:     valkey

%description
Sentra is a fast, low-memory local web development environment built natively
in Go and GTK4/Libadwaita for Fedora Workstation. It manages multi-version PHP,
Node.js, Composer, Auto-HTTPS (*.test), SQLite, MariaDB, Valkey/Redis, and a
local SMTP Mail Catcher inside isolated XDG user directories.

%prep
%autosetup -n %{name}-%{version}

%build
export CGO_ENABLED=1
go build -mod=vendor -ldflags="-s -w" -o bin/sentra ./cmd/sentra

%install
install -Dm0755 bin/sentra %{buildroot}%{_bindir}/sentra

mkdir -p %{buildroot}%{_datadir}/applications
cat << 'EOF' > %{buildroot}%{_datadir}/applications/id.sentra.DevSuite.desktop
[Desktop Entry]
Name=Sentra
Comment=Lightweight Local Web Development Suite
Exec=sentra
Icon=id.sentra.DevSuite
Terminal=false
Type=Application
Categories=Development;WebDevelopment;
StartupNotify=true
EOF

mkdir -p %{buildroot}%{_datadir}/icons/hicolor/scalable/apps
cat << 'EOF' > %{buildroot}%{_datadir}/icons/hicolor/scalable/apps/id.sentra.DevSuite.svg
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128">
  <rect width="128" height="128" rx="28" fill="#3584e4"/>
  <path d="M40 44h48v10H40zm0 18h36v10H40zm0 18h48v10H40z" fill="#ffffff"/>
</svg>
EOF

%files
%license LICENSE
%doc README.md
%{_bindir}/sentra
%{_datadir}/applications/id.sentra.DevSuite.desktop
%{_datadir}/icons/hicolor/scalable/apps/id.sentra.DevSuite.svg

%changelog
* Fri Nov 27 2026 Abdullah Syuja' <abdullah@abdullahsyuja.my.id> - 1.0.0-1
- Initial release of Sentra local web development suite