package postgresql

import (
	"database/sql"
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/lib/pq"
)

// The acceptance tests in this file don't call t.Parallel: they create and drop
// postgres_fdw in the postgres database, which other tests share.

func TestAccPostgresqlServer_Basic(t *testing.T) {
	postgresName := testUniqueName("myserver_postgres")
	fileName := testUniqueName("myserver_file")
	ownerName := testUniqueName("owner")
	config := fmt.Sprintf(testAccPostgresqlServerConfig,
		postgresName, fileName, ownerName,
		testUniqueName("with_owner"), testUniqueName("myserver_with_type"), testUniqueName("myserver_with_version"))

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featureServer)
			testSuperuserPreCheck(t)
			testDropExtensionsIfExist(t, "postgres_fdw", "file_fdw")
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlServerDestroy,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_file"),
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_with_owner"),
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_with_version"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_name", postgresName),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_owner", "postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "fdw_name", "postgres_fdw"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.host", "foo"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.dbname", "foodb"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.port", "5432"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_file", "server_name", fileName),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_file", "server_owner", "postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_file", "fdw_name", "file_fdw"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_with_owner", "server_owner", ownerName),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_with_type", "server_type", "slave"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_with_version", "server_version", "1.1.1"),
				),
			},
		},
	})
}

func testAccCheckPostgresqlServerDestroy(s *terraform.State) error {
	client := testAccProvider.Meta().(*Client)

	for _, rs := range s.RootModule().Resources {
		if rs.Type != "postgresql_server" {
			continue
		}

		txn, err := startTransaction(client, "")
		if err != nil {
			return err
		}
		defer deferredRollback(txn)

		exists, err := checkServerExists(txn, rs.Primary.ID)

		if err != nil {
			return fmt.Errorf("error checking foreign server %s", err)
		}

		if exists {
			return fmt.Errorf("Foreign Server still exists after destroy")
		}
	}

	return nil
}

func testAccCheckPostgresqlServerExists(n string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[n]
		if !ok {
			return fmt.Errorf("Resource not found: %s", n)
		}

		if rs.Primary.ID == "" {
			return fmt.Errorf("No ID is set")
		}

		serverName, ok := rs.Primary.Attributes[serverNameAttr]
		if !ok {
			return fmt.Errorf("No Attribute for server name is set")
		}

		client := testAccProvider.Meta().(*Client)
		txn, err := startTransaction(client, "")
		if err != nil {
			return err
		}
		defer deferredRollback(txn)

		exists, err := checkServerExists(txn, serverName)

		if err != nil {
			return fmt.Errorf("error checking foreign server %s", err)
		}

		if !exists {
			return fmt.Errorf("Foreign server not found")
		}

		return nil
	}
}

func TestAccPostgresqlServer_Update(t *testing.T) {
	name := testUniqueName("myserver_postgres")
	updatedName := testUniqueName("myserver_postgres_updated")

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featureServer)
			testSuperuserPreCheck(t)
			testDropExtensionsIfExist(t, "postgres_fdw")
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlServerDestroy,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges1, name),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_name", name),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges2, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_name", updatedName),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges3, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_type", "custom"),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges4, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "server_version", "1.2.3"),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges5, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.host", "local"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.dbname", "mydb"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.port", "25432"),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges6, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.sslmode", "require"),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges7, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
				),
			},
			{
				// Option values may contain "=" (#190); the plan after apply
				// must stay empty.
				Config: fmt.Sprintf(testAccPostgresqlServerChangesEqualsInValue, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.host", "foo"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.options", "-c statement_timeout=0"),
				),
			},
			{
				Config: fmt.Sprintf(testAccPostgresqlServerChanges8, updatedName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.myserver_postgres"),
					resource.TestCheckResourceAttr(
						"postgresql_server.myserver_postgres", "options.%", "0"),
				),
			},
		},
	})
}

func checkServerExists(txn *sql.Tx, serverName string) (bool, error) {
	var _rez bool
	err := txn.QueryRow("SELECT TRUE FROM pg_foreign_server WHERE srvname=$1", serverName).Scan(&_rez)
	switch {
	case err == sql.ErrNoRows:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("error reading info about foreign server: %s", err)
	}

	return true, nil
}

func TestAccPostgresqlServer_DropCascade(t *testing.T) {
	skipIfNotAcc(t)
	testSuperuserPreCheck(t)
	testDropExtensionsIfExist(t, "postgres_fdw")

	serverName := testUniqueName("myserver")
	var testAccPostgresqlServerConfig = fmt.Sprintf(`
resource "postgresql_extension" "ext_postgres_fdw" {
  name = "postgres_fdw"
}
	
resource "postgresql_server" "cascade" {
  server_name = "%s"
  fdw_name    = "postgres_fdw"
  options = {
	host   = "foo"
	dbname = "foodb"
	port   = "5432"
  }
  drop_cascade = true

  depends_on = [postgresql_extension.ext_postgres_fdw]
}
`, serverName)
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featureServer)
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlServerDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlServerConfig,
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.cascade"),
					resource.TestCheckResourceAttr("postgresql_server.cascade", "server_name", serverName),
					// This will create a dependency on the server.
					testAccCreateServerDependency(serverName),
				),
			},
		},
	})
}

func testAccCreateServerDependency(serverName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {

		client := testAccProvider.Meta().(*Client)
		db, err := client.Connect()
		if err != nil {
			return err
		}
		currentUser, err := getCurrentUser(db)
		if err != nil {
			return err
		}
		_, err = db.Exec(fmt.Sprintf("CREATE USER MAPPING FOR %s SERVER %s OPTIONS (user 'admin', password 'admin');", currentUser, serverName))
		if err != nil {
			return fmt.Errorf("could not create user mapping: %s", err)
		}

		return nil
	}
}

var testAccPostgresqlServerConfig = `
resource "postgresql_extension" "ext_postgres_fdw" {
  name = "postgres_fdw"
}

resource "postgresql_extension" "ext_file_fdw" {
  name = "file_fdw"
}

resource "postgresql_server" "myserver_postgres" {
  server_name = "%[1]s"
  fdw_name    = "postgres_fdw"
  options = {
    host   = "foo"
    dbname = "foodb"
    port   = "5432"
  }

  depends_on = [postgresql_extension.ext_postgres_fdw]
}


resource "postgresql_server" "myserver_file" {
  server_name = "%[2]s"
  fdw_name    = "file_fdw"  
  depends_on = [postgresql_extension.ext_file_fdw]
}

resource "postgresql_role" "owner" {
  name = "%[3]s"
}

resource "postgresql_server" "myserver_with_owner" {
  server_name  = "%[4]s"
  server_owner = postgresql_role.owner.name
  fdw_name     = "postgres_fdw"
  options = {
    host   = "foo"
    dbname = "foodb"
    port   = "5432"
  }

  depends_on = [postgresql_extension.ext_postgres_fdw]
}

resource "postgresql_server" "myserver_with_type" {
  server_name = "%[5]s"
  server_type = "slave"
  fdw_name    = "postgres_fdw"
  options = {
    host   = "foo"
    dbname = "foodb"
    port   = "5432"
  }

  depends_on = [postgresql_extension.ext_postgres_fdw]
}


resource "postgresql_server" "myserver_with_version" {
  server_name    = "%[6]s"
  server_version = "1.1.1"
  fdw_name       = "postgres_fdw"
  options = {
    host   = "foo"
    dbname = "foodb"
    port   = "5432"
  }

depends_on = [postgresql_extension.ext_postgres_fdw]
}

`

var testAccPostgresqlServerChanges1 = `
resource "postgresql_extension" "ext_postgres_fdw" {
  name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
  server_name = "%s"
  fdw_name    = "postgres_fdw"
  options = {
    host   = "foo"
    dbname = "foodb"
    port   = "5432"
  }
  depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges2 = `
resource "postgresql_extension" "ext_postgres_fdw" {
  name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name = "%s"
	fdw_name    = "postgres_fdw"
	options = {
		host   = "foo"
		dbname = "foodb"
		port   = "5432"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges3 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name = "%s"
	server_type = "custom"
	fdw_name    = "postgres_fdw"
	options = {
		host   = "foo"
		dbname = "foodb"
		port   = "5432"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges4 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	options = {
		host   = "foo"
		dbname = "foodb"
		port   = "5432"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges5 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	options = {
		host   = "local"
		dbname = "mydb"
		port   = "25432"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges6 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	options = {
		host    = "local"
		dbname  = "mydb"
		port    = "25432"
		sslmode = "require"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges7 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	options = {
		host   = "local"
		dbname = "mydb"
		port   = "25432"
	}
  
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChangesEqualsInValue = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	options = {
		host    = "foo"
		options = "-c statement_timeout=0"
	}

	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

var testAccPostgresqlServerChanges8 = `
resource "postgresql_extension" "ext_postgres_fdw" {
	name = "postgres_fdw"
}

resource "postgresql_server" "myserver_postgres" {
	server_name    = "%s"
	server_version = "1.2.3"
	fdw_name       = "postgres_fdw"
	depends_on = [postgresql_extension.ext_postgres_fdw]
}
`

// A foreign server must be importable by its name (#124). The read used to
// take the name from server_name, which is empty during import, so every
// import ended with "Cannot import non-existent remote object".
func TestAccPostgresqlServer_Import(t *testing.T) {
	ownerName := testUniqueName("owner")
	config := fmt.Sprintf(testAccPostgresqlServerConfig,
		testUniqueName("MyServer-Postgres"), testUniqueName("myserver_file"), ownerName,
		testUniqueName("with_owner"), testUniqueName("myserver_with_type"), testUniqueName("myserver_with_version"))

	importStep := func(resourceName string) resource.TestStep {
		return resource.TestStep{
			ResourceName:            resourceName,
			ImportState:             true,
			ImportStateVerify:       true,
			ImportStateVerifyIgnore: []string{serverDropCascadeAttr},
		}
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featureServer)
			testSuperuserPreCheck(t)
			testDropExtensionsIfExist(t, "postgres_fdw", "file_fdw")
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy:      testAccCheckPostgresqlServerDestroy,
		Steps: []resource.TestStep{
			{
				Config: config,
			},
			importStep("postgresql_server.myserver_postgres"),
			importStep("postgresql_server.myserver_file"),
			importStep("postgresql_server.myserver_with_owner"),
			importStep("postgresql_server.myserver_with_type"),
			importStep("postgresql_server.myserver_with_version"),
		},
	})
}

// A failed rename must keep the old name in state. With the new name in
// state, the next Read would look the server up by it and take over the
// server that already has that name (destroy would then drop it).
func TestAccPostgresqlServer_FailedRenameKeepsOldState(t *testing.T) {
	name := testUniqueName("myserver_app")
	otherName := testUniqueName("myserver_legacy")
	config := func(serverName string) string {
		return fmt.Sprintf(`
resource "postgresql_server" "test" {
  server_name = "%s"
  fdw_name    = "postgres_fdw"
}
`, serverName)
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			testCheckCompatibleVersion(t, featureServer)
			testSuperuserPreCheck(t)
			// Created out of band: the other server depends on it, so a
			// postgresql_extension resource could not be destroyed.
			testDropExtensionsIfExist(t, "postgres_fdw")
			pgConfig := getTestConfig(t)
			dbExecute(t, pgConfig.connStr("postgres"), "CREATE EXTENSION postgres_fdw")
			t.Cleanup(func() { testDropExtensionsIfExist(t, "postgres_fdw") })
		},
		ProviderFactories: testAccProviderFactories,
		CheckDestroy: resource.ComposeTestCheckFunc(
			testAccCheckPostgresqlServerDestroy,
			testAccCheckServerExistsByName(otherName),
		),
		Steps: []resource.TestStep{
			{
				Config: config(name),
				Check:  testAccCheckPostgresqlServerExists("postgresql_server.test"),
			},
			{
				PreConfig: func() {
					pgConfig := getTestConfig(t)
					dbExecute(t, pgConfig.connStr("postgres"), fmt.Sprintf(
						"CREATE SERVER %s FOREIGN DATA WRAPPER postgres_fdw", pq.QuoteIdentifier(otherName)))
				},
				Config:      config(otherName),
				ExpectError: regexp.MustCompile(`server "` + otherName + `" already exists`),
			},
			{
				Config:   config(name),
				PlanOnly: true,
			},
			{
				Config: config(name),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckPostgresqlServerExists("postgresql_server.test"),
					resource.TestCheckResourceAttr("postgresql_server.test", "server_name", name),
					resource.TestCheckResourceAttr("postgresql_server.test", "id", name),
				),
			},
		},
	})
}

func testAccCheckServerExistsByName(serverName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		client := testAccProvider.Meta().(*Client)
		txn, err := startTransaction(client, "")
		if err != nil {
			return err
		}
		defer deferredRollback(txn)

		exists, err := checkServerExists(txn, serverName)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("foreign server %s not found", serverName)
		}
		return nil
	}
}
